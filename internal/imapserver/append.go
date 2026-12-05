package imapserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/zephyraoss/haitatsu/internal/database/ent"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailboxmessage"
	"github.com/zephyraoss/haitatsu/internal/database/ent/message"
	"github.com/zephyraoss/haitatsu/internal/ids"
	"github.com/zephyraoss/haitatsu/internal/mailparse"
	"github.com/zephyraoss/haitatsu/internal/mailstore"
)

var errOverQuota = &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeOverQuota, Text: "Mailbox is over quota"}
var errTooBig = &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeTooBig, Text: "Message exceeds append limit"}

func (s *session) Append(mailboxName string, r imap.LiteralReader, options *imap.AppendOptions) (*imap.AppendData, error) {
	ctx := context.Background()
	c, err := s.resolve(ctx, mailboxName)
	if err != nil {
		return nil, err
	}
	if s.appendLimit > 0 && r.Size() > s.appendLimit {
		_, _ = io.Copy(io.Discard, r)
		return nil, errTooBig
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	raw = mailparse.NormalizeMessage(raw)
	flags := mailstore.Flags{}
	var createdAt time.Time
	if options != nil {
		flags = mailstore.ParseFlags(storeFlagStrings(options.Flags))
		createdAt = options.Time
	}
	if c.isLabel() {
		return s.appendToLabel(ctx, c, raw, flags, createdAt)
	}
	if strings.EqualFold(c.folder.Name, "Drafts") {
		flags.Draft = true
	}
	if over, err := s.store.MailboxOverQuota(ctx, s.mailboxID, int64(len(raw))); err != nil {
		return nil, err
	} else if over {
		return nil, errOverQuota
	}
	metadata := mailparse.Parse(raw)
	if existing, ok, err := s.existingAppend(ctx, c.folder.ID, sha256Hex(raw)); err != nil {
		return nil, err
	} else if ok {
		return &imap.AppendData{UID: imap.UID(existing.UID), UIDValidity: c.uidValidity}, nil
	}
	var submittedCopy *ent.MailboxMessage
	if c.folder.Name == "Sent" {
		if submittedCopy, err = s.findInFolderByRFCMessageID(ctx, c.folder.ID, metadata.RFCMessageID); err != nil {
			return nil, err
		}
	}
	msg, err := s.storeMessage(ctx, raw, metadata)
	if err != nil {
		return nil, err
	}
	attach := mailstore.Attach{
		MailboxID:    s.mailboxID,
		MessageID:    msg.ID,
		FolderID:     c.folder.ID,
		SizeBytes:    int64(len(raw)),
		Flags:        flags,
		CreatedAt:    createdAt,
		EnforceQuota: true,
	}
	var item *ent.MailboxMessage
	if submittedCopy != nil {
		item, err = s.store.Replace(ctx, submittedCopy, attach)
	} else {
		item, err = s.store.Attach(ctx, attach)
	}
	if err != nil {
		if errors.Is(err, mailstore.ErrOverQuota) {
			return nil, errOverQuota
		}
		return nil, err
	}
	return &imap.AppendData{UID: imap.UID(item.UID), UIDValidity: c.uidValidity}, nil
}

func (s *session) appendToLabel(ctx context.Context, c container, raw []byte, flags mailstore.Flags, createdAt time.Time) (*imap.AppendData, error) {
	metadata := mailparse.Parse(raw)
	existing, err := s.findMailboxMessage(ctx, sha256Hex(raw))
	if err != nil {
		return nil, err
	}
	if existing == nil {
		inbox, err := s.store.FolderByName(ctx, s.mailboxID, "INBOX")
		if err != nil {
			return nil, err
		}
		msg, err := s.storeMessage(ctx, raw, metadata)
		if err != nil {
			return nil, err
		}
		existing, err = s.store.Attach(ctx, mailstore.Attach{MailboxID: s.mailboxID, MessageID: msg.ID, FolderID: inbox.ID, SizeBytes: int64(len(raw)), Flags: flags, CreatedAt: createdAt, EnforceQuota: true})
		if err != nil {
			if errors.Is(err, mailstore.ErrOverQuota) {
				return nil, errOverQuota
			}
			return nil, err
		}
	}
	link, err := s.store.AddLabel(ctx, existing, c.label.ID)
	if err != nil {
		return nil, err
	}
	return &imap.AppendData{UID: imap.UID(link.UID), UIDValidity: c.uidValidity}, nil
}

func (s *session) findMailboxMessage(ctx context.Context, sha string) (*ent.MailboxMessage, error) {
	messageIDs, err := s.client.Message.Query().Where(message.Sha256EQ(sha)).IDs(ctx)
	if err != nil || len(messageIDs) == 0 {
		return nil, err
	}
	item, err := s.client.MailboxMessage.Query().Where(mailboxmessage.MailboxIDEQ(s.mailboxID), mailboxmessage.MessageIDIn(messageIDs...), mailboxmessage.DeletedAtIsNil()).First(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	return item, err
}

func (s *session) existingAppend(ctx context.Context, folderID string, sha string) (*ent.MailboxMessage, bool, error) {
	messageIDs, err := s.client.Message.Query().Where(message.Sha256EQ(sha)).IDs(ctx)
	if err != nil || len(messageIDs) == 0 {
		return nil, false, err
	}
	item, err := s.client.MailboxMessage.Query().Where(mailboxmessage.MailboxIDEQ(s.mailboxID), mailboxmessage.MessageIDIn(messageIDs...), mailboxmessage.FolderIDEQ(folderID), mailboxmessage.DeletedAtIsNil()).First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return item, true, nil
}

func (s *session) findInFolderByRFCMessageID(ctx context.Context, folderID string, rfcMessageID string) (*ent.MailboxMessage, error) {
	if rfcMessageID == "" {
		return nil, nil
	}
	messageIDs, err := s.client.Message.Query().Where(message.RfcMessageIDEQ(rfcMessageID)).IDs(ctx)
	if err != nil || len(messageIDs) == 0 {
		return nil, err
	}
	item, err := s.client.MailboxMessage.Query().Where(mailboxmessage.MailboxIDEQ(s.mailboxID), mailboxmessage.MessageIDIn(messageIDs...), mailboxmessage.FolderIDEQ(folderID), mailboxmessage.DeletedAtIsNil()).First(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	return item, err
}

func (s *session) storeMessage(ctx context.Context, raw []byte, metadata mailparse.Metadata) (*ent.Message, error) {
	messageID := ids.New().String()
	key := messageObjectKey(time.Now().UTC(), messageID)
	if err := s.blobs.PutMessage(ctx, key, raw); err != nil {
		return nil, err
	}
	create := s.client.Message.Create().
		SetID(messageID).
		SetTraceID(ids.New().String()).
		SetBlobKey(key).
		SetSha256(sha256Hex(raw)).
		SetSizeBytes(int64(len(raw))).
		SetHeaders(metadata.Headers).
		SetHeaderBlock(metadata.HeaderBlock).
		SetReferenceIds(metadata.ReferenceIDs).
		SetFromAddresses(metadata.From).
		SetToAddresses(metadata.To).
		SetCcAddresses(metadata.CC).
		SetBccAddresses(metadata.BCC).
		SetSubject(metadata.Subject).
		SetTextBodyExtract(metadata.TextExtract).
		SetHTMLBodyExtract(metadata.HTMLExtract).
		SetAttachments(metadata.Attachments).
		SetAuthResults(map[string]any{})
	if metadata.RFCMessageID != "" {
		create.SetRfcMessageID(metadata.RFCMessageID)
	}
	if metadata.Date != nil {
		create.SetDate(*metadata.Date)
	}
	return create.Save(ctx)
}

func messageObjectKey(t time.Time, messageID string) string {
	return fmt.Sprintf("messages/%04d/%02d/%02d/%s.eml", t.Year(), t.Month(), t.Day(), messageID)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
