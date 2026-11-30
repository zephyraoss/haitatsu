package api

import (
	"errors"
	"fmt"
	"mime"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/gofiber/fiber/v3"

	"github.com/zephyraoss/haitatsu/internal/database/ent"
	"github.com/zephyraoss/haitatsu/internal/database/ent/folder"
	"github.com/zephyraoss/haitatsu/internal/database/ent/label"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailboxmessage"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailboxmessagelabel"
	"github.com/zephyraoss/haitatsu/internal/database/ent/message"
	"github.com/zephyraoss/haitatsu/internal/database/ent/predicate"
	"github.com/zephyraoss/haitatsu/internal/mailparse"
	"github.com/zephyraoss/haitatsu/internal/mailstore"
)

type mailboxMessageUpdateRequest struct {
	Read           *bool    `json:"read"`
	Flagged        *bool    `json:"flagged"`
	Answered       *bool    `json:"answered"`
	Draft          *bool    `json:"draft"`
	Keywords       []string `json:"keywords"`
	AddKeywords    []string `json:"add_keywords"`
	RemoveKeywords []string `json:"remove_keywords"`
}

type moveMessageRequest struct {
	FolderID string `json:"folder_id"`
}

type copyMessageRequest struct {
	FolderID     string `json:"folder_id"`
	RemoveSource bool   `json:"remove_source"`
}

const maxKeywordLength = 128

type messageLabelRequest struct {
	LabelID string `json:"label_id"`
}

type mailboxMessageResponse struct {
	MailboxMessage *ent.MailboxMessage `json:"mailbox_message"`
	Message        *ent.Message        `json:"message"`
	Labels         []*ent.Label        `json:"labels"`
}

var postgresPlaceholder = regexp.MustCompile(`\$[0-9]+`)

const messageSearchVector = "to_tsvector('english', coalesce(subject, '') || ' ' || coalesce(from_addresses::text, '') || ' ' || coalesce(to_addresses::text, '') || ' ' || coalesce(cc_addresses::text, '') || ' ' || coalesce(text_body_extract, '') || ' ' || coalesce(html_body_extract, '') || ' ' || coalesce(attachments::text, ''))"

type messageSearch struct {
	Terms         []string
	From          string
	To            string
	CC            string
	Subject       string
	Label         string
	Folder        string
	HasAttachment bool
	Read          *bool
	Flagged       *bool
	Tag           string
	Keyword       string
	After         *time.Time
	Before        *time.Time
}

func (h *Handler) listMessages(c fiber.Ctx) error {
	limit := requestLimit(c)
	cur, hasCursor, ok := requestCursor(c)
	if !ok {
		return problem(c, fiber.StatusBadRequest, "invalid_cursor", "Cursor is invalid")
	}
	query := h.client.MailboxMessage.Query().
		Where(mailboxmessage.MailboxIDEQ(c.Params("mailbox_id")), mailboxmessage.DeletedAtIsNil()).
		Order(mailboxmessage.ByCreatedAt(entsql.OrderDesc()), mailboxmessage.ByID(entsql.OrderDesc())).
		Limit(limit + 1)
	if hasCursor {
		query.Where(cursorPredicate[predicate.MailboxMessage](mailboxmessage.FieldCreatedAt, mailboxmessage.FieldID, cur))
	}

	if folderID := c.Query("folder_id"); folderID != "" {
		query.Where(mailboxmessage.FolderIDEQ(folderID))
	}
	if read := c.Query("read"); read != "" {
		query.Where(mailboxmessage.ReadEQ(read == "true"))
	}
	if flagged := c.Query("flagged"); flagged != "" {
		query.Where(mailboxmessage.FlaggedEQ(flagged == "true"))
	}
	if keyword := c.Query("keyword"); keyword != "" {
		query.Where(hasKeyword(keyword))
	}
	if keyword := c.Query("not_keyword"); keyword != "" {
		query.Where(mailboxmessage.Or(mailboxmessage.KeywordsIsNil(), mailboxmessage.Not(hasKeyword(keyword))))
	}
	if labelID := c.Query("label_id"); labelID != "" {
		ids, err := h.mailboxMessageIDsForLabel(c, labelID)
		if err != nil {
			return problem(c, fiber.StatusInternalServerError, "message_label_filter_failed", "Failed to filter messages by label")
		}
		query.Where(mailboxmessage.IDIn(ids...))
	}
	if rawSearch := strings.TrimSpace(c.Query("q")); rawSearch != "" {
		search := parseMessageSearch(rawSearch)
		if err := h.applyMailboxSearch(c, query, search); err != nil {
			return problem(c, fiber.StatusBadRequest, "invalid_message_search", err.Error())
		}
		query.Where(messageSearchPredicate(search, h.dialect))
	}

	items, err := query.All(c.Context())
	if err != nil {
		return problem(c, fiber.StatusInternalServerError, "message_list_failed", "Failed to list messages")
	}
	page, next := nextCursor(items, limit, func(item *ent.MailboxMessage) (string, string) { return cursorTime(item.CreatedAt), item.ID })
	responses, err := h.mailboxMessageResponses(c, page)
	if err != nil {
		return problem(c, fiber.StatusInternalServerError, "message_load_failed", "Failed to load messages")
	}
	return list(c, responses, limit, next)
}

func (h *Handler) getMessage(c fiber.Ctx) error {
	item, err := h.client.MailboxMessage.Get(c.Context(), c.Params("id"))
	if err != nil {
		return entProblem(c, err, "message_not_found", "Message not found")
	}
	response, err := h.mailboxMessageResponse(c, item)
	if err != nil {
		return problem(c, fiber.StatusInternalServerError, "message_load_failed", "Failed to load message")
	}
	return data(c, response)
}

func (h *Handler) downloadRawMessage(c fiber.Ctx) error {
	msg, err := h.messageForMailboxMessage(c)
	if err != nil {
		return entProblem(c, err, "message_not_found", "Message not found")
	}
	raw, err := h.store.GetMessage(c.Context(), msg.BlobKey)
	if err != nil {
		return problem(c, fiber.StatusInternalServerError, "raw_message_download_failed", "Failed to download raw message")
	}
	c.Set("Content-Type", "message/rfc822")
	c.Set("X-Content-Type-Options", "nosniff")
	c.Set("Content-Disposition", `attachment; filename="`+msg.ID+`.eml"`)
	return c.Send(raw)
}

func (h *Handler) downloadAttachment(c fiber.Ctx) error {
	partIndex, err := strconv.Atoi(c.Params("attachment_id"))
	if err != nil || partIndex <= 0 {
		return problem(c, fiber.StatusBadRequest, "invalid_attachment", "Attachment ID must be a positive part index")
	}
	msg, err := h.messageForMailboxMessage(c)
	if err != nil {
		return entProblem(c, err, "message_not_found", "Message not found")
	}
	raw, err := h.store.GetMessage(c.Context(), msg.BlobKey)
	if err != nil {
		return problem(c, fiber.StatusInternalServerError, "attachment_download_failed", "Failed to download attachment")
	}
	attachment, err := mailparse.ExtractAttachment(raw, partIndex)
	if err != nil {
		return problem(c, fiber.StatusNotFound, "attachment_not_found", "Attachment not found")
	}
	c.Set("Content-Type", downloadContentType(attachment.ContentType))
	c.Set("X-Content-Type-Options", "nosniff")
	filename := safeFilename(attachment.Filename)
	if filename == "" {
		filename = "attachment-" + strconv.Itoa(partIndex)
	}
	c.Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	return c.Send(attachment.Data)
}

func (h *Handler) updateMailboxMessage(c fiber.Ctx) error {
	var req mailboxMessageUpdateRequest
	if err := c.Bind().JSON(&req); err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_request", "Invalid JSON body")
	}
	if req.Keywords != nil && (req.AddKeywords != nil || req.RemoveKeywords != nil) {
		return problem(c, fiber.StatusBadRequest, "invalid_keywords", "Use keywords or add_keywords and remove_keywords, not both")
	}
	for _, keywords := range [][]string{req.Keywords, req.AddKeywords, req.RemoveKeywords} {
		if keyword, found := firstInvalidKeyword(keywords); found {
			return problem(c, fiber.StatusBadRequest, "invalid_keyword", fmt.Sprintf("Keyword %q is not a valid IMAP keyword", keyword))
		}
	}
	item, err := h.client.MailboxMessage.Get(c.Context(), c.Params("id"))
	if err != nil {
		return entProblem(c, err, "message_not_found", "Message not found")
	}
	updated, err := h.mail.UpdateFlags(c.Context(), item, func(flags *mailstore.Flags) {
		applyMessageUpdate(flags, req)
	})
	if err != nil {
		return entProblem(c, err, "message_update_failed", "Failed to update message")
	}
	return data(c, updated)
}

func applyMessageUpdate(flags *mailstore.Flags, req mailboxMessageUpdateRequest) {
	if req.Read != nil {
		flags.Seen = *req.Read
	}
	if req.Flagged != nil {
		flags.Flagged = *req.Flagged
	}
	if req.Answered != nil {
		flags.Answered = *req.Answered
	}
	if req.Draft != nil {
		flags.Draft = *req.Draft
	}
	if req.Keywords != nil {
		flags.Keywords = slices.Clone(req.Keywords)
	}
	for _, keyword := range req.RemoveKeywords {
		flags.Set(keyword, false)
	}
	for _, keyword := range req.AddKeywords {
		flags.Set(keyword, true)
	}
}

func firstInvalidKeyword(keywords []string) (string, bool) {
	for _, keyword := range keywords {
		if !validKeyword(keyword) {
			return keyword, true
		}
	}
	return "", false
}

func validKeyword(keyword string) bool {
	if keyword == "" || len(keyword) > maxKeywordLength {
		return false
	}
	for _, char := range keyword {
		if char <= ' ' || char >= 0x7f || strings.ContainsRune(`(){%*"\]`, char) {
			return false
		}
	}
	return true
}

func hasKeyword(keyword string) predicate.MailboxMessage {
	return func(s *entsql.Selector) {
		s.Where(sqljson.ValueContains(s.C(mailboxmessage.FieldKeywords), keyword))
	}
}

func (h *Handler) copyMessage(c fiber.Ctx) error {
	var req copyMessageRequest
	if err := c.Bind().JSON(&req); err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_request", "Invalid JSON body")
	}
	if req.FolderID == "" {
		return problem(c, fiber.StatusBadRequest, "folder_id_required", "Folder ID is required")
	}
	item, err := h.client.MailboxMessage.Get(c.Context(), c.Params("id"))
	if err != nil {
		return entProblem(c, err, "message_not_found", "Message not found")
	}
	if item.DeletedAt != nil {
		return problem(c, fiber.StatusNotFound, "message_not_found", "Message not found")
	}
	target, err := h.client.Folder.Get(c.Context(), req.FolderID)
	if err != nil {
		return entProblem(c, err, "folder_not_found", "Folder not found")
	}
	if target.MailboxID == item.MailboxID {
		return problem(c, fiber.StatusBadRequest, "same_mailbox", "Folder belongs to the message's own mailbox; use move instead")
	}
	targetMailbox, err := h.client.Mailbox.Get(c.Context(), target.MailboxID)
	if err != nil {
		return entProblem(c, err, "mailbox_not_found", "Mailbox not found")
	}
	if targetMailbox.DeletedAt != nil || targetMailbox.Status != "active" {
		return problem(c, fiber.StatusConflict, "mailbox_inactive", "Target mailbox is not active")
	}
	copied, err := h.mail.CopyToFolder(c.Context(), item, target, req.RemoveSource)
	switch {
	case errors.Is(err, mailstore.ErrAlreadyInMailbox):
		return problem(c, fiber.StatusConflict, "message_exists", "Message is already in the target mailbox")
	case errors.Is(err, mailstore.ErrOverQuota):
		return problem(c, fiber.StatusUnprocessableEntity, "target_over_quota", "Target mailbox is over quota")
	case err != nil:
		return entProblem(c, err, "message_copy_failed", "Failed to copy message")
	}
	return created(c, copied)
}

func (h *Handler) messageForMailboxMessage(c fiber.Ctx) (*ent.Message, error) {
	item, err := h.client.MailboxMessage.Get(c.Context(), c.Params("id"))
	if err != nil {
		return nil, err
	}
	return h.client.Message.Get(c.Context(), item.MessageID)
}

func (h *Handler) moveMessage(c fiber.Ctx) error {
	var req moveMessageRequest
	if err := c.Bind().JSON(&req); err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_request", "Invalid JSON body")
	}
	if req.FolderID == "" {
		return problem(c, fiber.StatusBadRequest, "folder_id_required", "Folder ID is required")
	}
	item, err := h.client.MailboxMessage.Get(c.Context(), c.Params("id"))
	if err != nil {
		return entProblem(c, err, "message_not_found", "Message not found")
	}
	folder, err := h.client.Folder.Get(c.Context(), req.FolderID)
	if err != nil {
		return entProblem(c, err, "folder_not_found", "Folder not found")
	}
	if folder.MailboxID != item.MailboxID {
		return problem(c, fiber.StatusBadRequest, "folder_mailbox_mismatch", "Folder does not belong to message mailbox")
	}
	item, err = h.mail.Move(c.Context(), item, req.FolderID)
	if err != nil {
		return entProblem(c, err, "message_move_failed", "Failed to move message")
	}
	return data(c, item)
}

func (h *Handler) deleteMessage(c fiber.Ctx) error {
	if c.Query("force") == "true" {
		return h.permanentlyDeleteMessage(c)
	}
	item, err := h.moveToSystemFolder(c, "Trash")
	if err != nil {
		return err
	}
	return data(c, item)
}

func (h *Handler) restoreMessage(c fiber.Ctx) error {
	item, err := h.moveToSystemFolder(c, "INBOX")
	if err != nil {
		return err
	}
	return data(c, item)
}

func (h *Handler) permanentlyDeleteMessage(c fiber.Ctx) error {
	item, err := h.client.MailboxMessage.Get(c.Context(), c.Params("id"))
	if err != nil {
		return entProblem(c, err, "message_not_found", "Message not found")
	}
	if err := h.mail.SoftDelete(c.Context(), item); err != nil {
		return entProblem(c, err, "message_delete_failed", "Failed to permanently delete message")
	}
	item, err = h.client.MailboxMessage.Get(c.Context(), item.ID)
	if err != nil {
		return entProblem(c, err, "message_not_found", "Message not found")
	}
	return data(c, item)
}

func (h *Handler) addMessageLabel(c fiber.Ctx) error {
	var req messageLabelRequest
	if err := c.Bind().JSON(&req); err != nil {
		return problem(c, fiber.StatusBadRequest, "invalid_request", "Invalid JSON body")
	}
	if req.LabelID == "" {
		return problem(c, fiber.StatusBadRequest, "label_id_required", "Label ID is required")
	}
	item, err := h.client.MailboxMessage.Get(c.Context(), c.Params("id"))
	if err != nil {
		return entProblem(c, err, "message_not_found", "Message not found")
	}
	label, err := h.client.Label.Get(c.Context(), req.LabelID)
	if err != nil {
		return entProblem(c, err, "label_not_found", "Label not found")
	}
	if label.MailboxID != item.MailboxID {
		return problem(c, fiber.StatusBadRequest, "label_mailbox_mismatch", "Label does not belong to message mailbox")
	}
	link, err := h.mail.AddLabel(c.Context(), item, req.LabelID)
	if err != nil {
		return entProblem(c, err, "message_label_failed", "Failed to add message label")
	}
	return created(c, link)
}

func (h *Handler) removeMessageLabel(c fiber.Ctx) error {
	item, err := h.client.MailboxMessage.Get(c.Context(), c.Params("id"))
	if err != nil {
		return entProblem(c, err, "message_not_found", "Message not found")
	}
	if err := h.mail.RemoveLabel(c.Context(), item, c.Params("label_id")); err != nil {
		return problem(c, fiber.StatusInternalServerError, "message_label_remove_failed", "Failed to remove message label")
	}
	return empty(c)
}

func (h *Handler) moveToSystemFolder(c fiber.Ctx, name string) (*ent.MailboxMessage, error) {
	item, err := h.client.MailboxMessage.Get(c.Context(), c.Params("id"))
	if err != nil {
		return nil, entProblem(c, err, "message_not_found", "Message not found")
	}
	moved, err := h.mail.MoveToFolderName(c.Context(), item, name)
	if err != nil {
		return nil, entProblem(c, err, "folder_not_found", "Folder not found")
	}
	return moved, nil
}

func (h *Handler) mailboxMessageResponses(c fiber.Ctx, items []*ent.MailboxMessage) ([]mailboxMessageResponse, error) {
	if len(items) == 0 {
		return []mailboxMessageResponse{}, nil
	}
	messageIDs := make([]string, 0, len(items))
	itemIDs := make([]string, 0, len(items))
	for _, item := range items {
		messageIDs = append(messageIDs, item.MessageID)
		itemIDs = append(itemIDs, item.ID)
	}
	msgs, err := h.client.Message.Query().Where(message.IDIn(messageIDs...)).All(c.Context())
	if err != nil {
		return nil, err
	}
	msgByID := make(map[string]*ent.Message, len(msgs))
	for _, msg := range msgs {
		msgByID[msg.ID] = msg
	}
	links, err := h.client.MailboxMessageLabel.Query().Where(mailboxmessagelabel.MailboxMessageIDIn(itemIDs...)).All(c.Context())
	if err != nil {
		return nil, err
	}
	labelByID := map[string]*ent.Label{}
	if len(links) > 0 {
		labelIDs := make([]string, 0, len(links))
		for _, link := range links {
			labelIDs = append(labelIDs, link.LabelID)
		}
		labels, err := h.client.Label.Query().Where(label.IDIn(labelIDs...)).All(c.Context())
		if err != nil {
			return nil, err
		}
		for _, item := range labels {
			labelByID[item.ID] = item
		}
	}
	labelsByItem := make(map[string][]*ent.Label, len(items))
	for _, link := range links {
		if item, ok := labelByID[link.LabelID]; ok {
			labelsByItem[link.MailboxMessageID] = append(labelsByItem[link.MailboxMessageID], item)
		}
	}
	responses := make([]mailboxMessageResponse, 0, len(items))
	for _, item := range items {
		msg, ok := msgByID[item.MessageID]
		if !ok {
			return nil, fmt.Errorf("message %s not found", item.MessageID)
		}
		responses = append(responses, mailboxMessageResponse{MailboxMessage: item, Message: msg, Labels: labelsByItem[item.ID]})
	}
	return responses, nil
}

func (h *Handler) mailboxMessageResponse(c fiber.Ctx, item *ent.MailboxMessage) (mailboxMessageResponse, error) {
	msg, err := h.client.Message.Get(c.Context(), item.MessageID)
	if err != nil {
		return mailboxMessageResponse{}, err
	}
	labels, err := h.labelsForMailboxMessage(c, item.ID)
	if err != nil {
		return mailboxMessageResponse{}, err
	}
	return mailboxMessageResponse{MailboxMessage: item, Message: msg, Labels: labels}, nil
}

func (h *Handler) labelsForMailboxMessage(c fiber.Ctx, mailboxMessageID string) ([]*ent.Label, error) {
	links, err := h.client.MailboxMessageLabel.Query().Where(mailboxmessagelabel.MailboxMessageIDEQ(mailboxMessageID)).All(c.Context())
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(links))
	for _, link := range links {
		ids = append(ids, link.LabelID)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return h.client.Label.Query().Where(label.IDIn(ids...)).All(c.Context())
}

func (h *Handler) mailboxMessageIDsForLabel(c fiber.Ctx, labelID string) ([]string, error) {
	links, err := h.client.MailboxMessageLabel.Query().Where(mailboxmessagelabel.LabelIDEQ(labelID)).All(c.Context())
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(links))
	for _, link := range links {
		ids = append(ids, link.MailboxMessageID)
	}
	return ids, nil
}

func parseMessageSearch(value string) messageSearch {
	var search messageSearch
	for _, token := range searchTokens(value) {
		key, raw, ok := strings.Cut(token, ":")
		if !ok {
			search.Terms = append(search.Terms, token)
			continue
		}
		raw = strings.Trim(raw, `"`)
		switch strings.ToLower(key) {
		case "from":
			search.From = raw
		case "to":
			search.To = raw
		case "cc":
			search.CC = raw
		case "subject":
			search.Subject = raw
		case "label":
			search.Label = raw
		case "folder":
			search.Folder = raw
		case "has":
			search.HasAttachment = raw == "attachment"
		case "is":
			if raw == "read" {
				search.Read = boolPtr(true)
			}
			if raw == "unread" {
				search.Read = boolPtr(false)
			}
			if raw == "flagged" {
				search.Flagged = boolPtr(true)
			}
		case "tag":
			search.Tag = raw
		case "keyword":
			search.Keyword = raw
		case "after":
			search.After = parseSearchDate(raw)
		case "before":
			search.Before = parseSearchDate(raw)
		default:
			search.Terms = append(search.Terms, token)
		}
	}
	return search
}

func (h *Handler) applyMailboxSearch(c fiber.Ctx, query *ent.MailboxMessageQuery, search messageSearch) error {
	if search.Read != nil {
		query.Where(mailboxmessage.ReadEQ(*search.Read))
	}
	if search.Flagged != nil {
		query.Where(mailboxmessage.FlaggedEQ(*search.Flagged))
	}
	if search.Tag != "" {
		query.Where(mailboxmessage.PlusTagEQ(search.Tag))
	}
	if search.Keyword != "" {
		query.Where(hasKeyword(search.Keyword))
	}
	if search.Folder != "" {
		folder, err := h.client.Folder.Query().Where(folder.MailboxIDEQ(c.Params("mailbox_id")), folder.NameEQ(search.Folder)).Only(c.Context())
		if err != nil {
			return fmt.Errorf("folder not found")
		}
		query.Where(mailboxmessage.FolderIDEQ(folder.ID))
	}
	if search.Label != "" {
		label, err := h.client.Label.Query().Where(label.MailboxIDEQ(c.Params("mailbox_id")), label.NameEQ(search.Label)).Only(c.Context())
		if err != nil {
			return fmt.Errorf("label not found")
		}
		ids, err := h.mailboxMessageIDsForLabel(c, label.ID)
		if err != nil {
			return err
		}
		query.Where(mailboxmessage.IDIn(ids...))
	}
	return nil
}

func messageSearchClause(search messageSearch, dbDialect string, messageIDColumn string) (string, []any) {
	where, args := messageSearchWhere(search, dbDialect)
	if len(where) == 0 {
		return "", nil
	}
	from := "messages"
	if len(search.Terms) > 0 && dbDialect == dialect.Postgres {
		from = "messages, websearch_to_tsquery('english', $1) query"
	} else if sqliteFTSQuery(search.Terms) != "" {
		from = "messages JOIN messages_search ON messages_search.message_id = messages.id"
	}
	return "EXISTS (SELECT 1 FROM " + from + " WHERE messages.id = " + messageIDColumn + " AND " + strings.Join(where, " AND ") + ")", args
}

func messageSearchPredicate(search messageSearch, dbDialect string) predicate.MailboxMessage {
	return func(s *entsql.Selector) {
		clause, args := messageSearchClause(search, dbDialect, s.C(mailboxmessage.FieldMessageID))
		if clause == "" {
			return
		}
		s.Where(entsql.P(func(b *entsql.Builder) {
			query := clause
			if dbDialect == dialect.Postgres {
				offset := b.Total()
				query = postgresPlaceholder.ReplaceAllStringFunc(query, func(match string) string {
					n, _ := strconv.Atoi(match[1:])
					return "$" + strconv.Itoa(n+offset)
				})
			}
			b.Join(entsql.Expr(query, args...))
		}))
	}
}

func messageSearchWhere(search messageSearch, dbDialect string) ([]string, []any) {
	var where []string
	var args []any
	addPostgres := func(clause string, value any) {
		args = append(args, value)
		where = append(where, fmt.Sprintf(clause, len(args)))
	}
	addSQLite := func(clause string, value any) {
		args = append(args, value)
		where = append(where, clause)
	}
	if len(search.Terms) > 0 && dbDialect == dialect.Postgres {
		args = append(args, strings.Join(search.Terms, " "))
		where = append(where, messageSearchVector+" @@ query")
	} else if terms := sqliteFTSQuery(search.Terms); terms != "" {
		addSQLite("messages_search MATCH ?", terms)
	}
	if search.From != "" {
		if dbDialect == dialect.Postgres {
			addPostgres("from_addresses::text ILIKE '%%' || $%d || '%%'", search.From)
		} else {
			addSQLite("lower(CAST(messages.from_addresses AS TEXT)) LIKE '%' || lower(?) || '%'", search.From)
		}
	}
	if search.To != "" {
		if dbDialect == dialect.Postgres {
			addPostgres("to_addresses::text ILIKE '%%' || $%d || '%%'", search.To)
		} else {
			addSQLite("lower(CAST(messages.to_addresses AS TEXT)) LIKE '%' || lower(?) || '%'", search.To)
		}
	}
	if search.CC != "" {
		if dbDialect == dialect.Postgres {
			addPostgres("cc_addresses::text ILIKE '%%' || $%d || '%%'", search.CC)
		} else {
			addSQLite("lower(CAST(messages.cc_addresses AS TEXT)) LIKE '%' || lower(?) || '%'", search.CC)
		}
	}
	if search.Subject != "" {
		if dbDialect == dialect.Postgres {
			addPostgres("subject ILIKE '%%' || $%d || '%%'", search.Subject)
		} else {
			addSQLite("lower(messages.subject) LIKE '%' || lower(?) || '%'", search.Subject)
		}
	}
	if search.HasAttachment {
		if dbDialect == dialect.Postgres {
			where = append(where, "jsonb_array_length(attachments) > 0")
		} else {
			where = append(where, "json_array_length(messages.attachments) > 0")
		}
	}
	if search.After != nil {
		if dbDialect == dialect.Postgres {
			addPostgres("coalesce(date, created_at) >= $%d", *search.After)
		} else {
			addSQLite("datetime(coalesce(messages.date, messages.created_at)) >= datetime(?)", *search.After)
		}
	}
	if search.Before != nil {
		if dbDialect == dialect.Postgres {
			addPostgres("coalesce(date, created_at) <= $%d", *search.Before)
		} else {
			addSQLite("datetime(coalesce(messages.date, messages.created_at)) <= datetime(?)", *search.Before)
		}
	}
	return where, args
}

func sqliteFTSQuery(terms []string) string {
	quoted := make([]string, 0, len(terms))
	for _, term := range terms {
		term = strings.TrimSpace(strings.Trim(term, `"`))
		if term == "" {
			continue
		}
		quoted = append(quoted, `"`+strings.ReplaceAll(term, `"`, `""`)+`"`)
	}
	return strings.Join(quoted, " AND ")
}

func searchTokens(value string) []string {
	var tokens []string
	var current strings.Builder
	inQuote := false
	for _, char := range value {
		switch {
		case char == '"':
			inQuote = !inQuote
			current.WriteRune(char)
		case char == ' ' && !inQuote:
			if current.Len() > 0 {
				tokens = append(tokens, current.String())
				current.Reset()
			}
		default:
			current.WriteRune(char)
		}
	}
	if current.Len() > 0 {
		tokens = append(tokens, current.String())
	}
	return tokens
}

func parseSearchDate(value string) *time.Time {
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			return &parsed
		}
	}
	return nil
}

func boolPtr(value bool) *bool {
	return &value
}

func safeFilename(value string) string {
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	value = strings.ReplaceAll(value, `"`, "'")
	return strings.TrimSpace(value)
}

// downloadContentType returns a Content-Type safe to serve for downloaded
// attachments. Browser-renderable types that can execute script are replaced
// with application/octet-stream.
func downloadContentType(contentType string) string {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType == "" {
		return "application/octet-stream"
	}
	switch strings.ToLower(mediaType) {
	case "text/html", "application/xhtml+xml", "image/svg+xml", "text/xml", "application/xml",
		"text/javascript", "application/javascript", "application/x-javascript", "application/ecmascript":
		return "application/octet-stream"
	}
	return contentType
}
