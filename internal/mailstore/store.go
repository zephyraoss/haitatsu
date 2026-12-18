package mailstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"entgo.io/ent/dialect/sql"

	"github.com/zephyraoss/haitatsu/internal/database/ent"
	"github.com/zephyraoss/haitatsu/internal/database/ent/folder"
	"github.com/zephyraoss/haitatsu/internal/database/ent/label"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailbox"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailboxmessage"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailboxmessagelabel"
	"github.com/zephyraoss/haitatsu/internal/database/ent/message"
)

var ErrOverQuota = errors.New("mailbox over quota")

var ErrAlreadyInMailbox = errors.New("message already in mailbox")

var SystemFolders = []string{"INBOX", "Sent", "Drafts", "Trash", "Junk", "Archive"}

type Store struct {
	client   *ent.Client
	notifier *Notifier
}

type Attach struct {
	MailboxID       string
	MessageID       string
	FolderID        string
	SizeBytes       int64
	OriginalRcpt    string
	BaseRcpt        string
	PlusTag         string
	ResolvedRouteID string
	Flags           Flags
	CreatedAt       time.Time
	EnforceQuota    bool
}

func New(client *ent.Client, notifier *Notifier) *Store {
	return &Store{client: client, notifier: notifier}
}

func (s *Store) Client() *ent.Client { return s.client }

func (s *Store) Notifier() *Notifier { return s.notifier }

func (s *Store) CreateDefaultFolders(ctx context.Context, mailboxID string) error {
	for _, name := range SystemFolders {
		if _, err := s.client.Folder.Create().SetMailboxID(mailboxID).SetName(name).SetSystem(true).SetUIDValidity(NewUIDValidity()).Save(ctx); err != nil && !ent.IsConstraintError(err) {
			return err
		}
	}
	return nil
}

func (s *Store) CreateFolder(ctx context.Context, mailboxID string, name string, system bool) (*ent.Folder, error) {
	return s.client.Folder.Create().SetMailboxID(mailboxID).SetName(name).SetSystem(system).SetUIDValidity(NewUIDValidity()).Save(ctx)
}

func (s *Store) CreateLabel(ctx context.Context, mailboxID string, name string) (*ent.Label, error) {
	return s.client.Label.Create().SetMailboxID(mailboxID).SetName(name).SetUIDValidity(NewUIDValidity()).Save(ctx)
}

func NewUIDValidity() uint32 {
	return uint32(time.Now().Unix())
}

func (s *Store) FolderByName(ctx context.Context, mailboxID string, name string) (*ent.Folder, error) {
	return s.client.Folder.Query().Where(folder.MailboxIDEQ(mailboxID), folder.NameEQ(name)).Only(ctx)
}

func (s *Store) Attach(ctx context.Context, params Attach) (*ent.MailboxMessage, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	item, err := attachInTx(ctx, tx.Client(), params)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.NotifyAttached(ctx, params, item)
	return item, nil
}

// AttachInTx attaches within the caller's transaction. The caller must call
// NotifyAttached after committing.
func (s *Store) AttachInTx(ctx context.Context, tx *ent.Tx, params Attach) (*ent.MailboxMessage, error) {
	return attachInTx(ctx, tx.Client(), params)
}

func (s *Store) NotifyAttached(ctx context.Context, params Attach, item *ent.MailboxMessage) {
	s.notifier.Publish(ctx, Change{MailboxID: params.MailboxID, Container: FolderContainer(params.FolderID), Kind: ChangeExists, UID: item.UID})
}

// LockMailbox takes a write lock on the mailbox row for the duration of tx so
// that check-then-write sequences against the mailbox are serialized.
func LockMailbox(ctx context.Context, tx *ent.Tx, mailboxID string) error {
	n, err := tx.Client().Mailbox.Update().Where(mailbox.IDEQ(mailboxID)).AddUsedBytes(0).Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		_, err := tx.Client().Mailbox.Get(ctx, mailboxID)
		return err
	}
	return nil
}

func attachInTx(ctx context.Context, client *ent.Client, params Attach) (*ent.MailboxMessage, error) {
	if err := addUsedBytes(ctx, client, params.MailboxID, params.SizeBytes, params.EnforceQuota); err != nil {
		return nil, err
	}
	uid, seq, err := allocateFolderUID(ctx, client, params.FolderID)
	if err != nil {
		return nil, err
	}
	create := client.MailboxMessage.Create().
		SetMailboxID(params.MailboxID).
		SetMessageID(params.MessageID).
		SetFolderID(params.FolderID).
		SetUID(uid).SetModSeq(seq).
		SetOriginalRcpt(params.OriginalRcpt).
		SetBaseRcpt(params.BaseRcpt)
	if params.PlusTag != "" {
		create.SetPlusTag(params.PlusTag)
	}
	if params.ResolvedRouteID != "" {
		create.SetResolvedRouteID(params.ResolvedRouteID)
	}
	if !params.CreatedAt.IsZero() {
		create.SetCreatedAt(params.CreatedAt.UTC())
	}
	keywords := params.Flags.Keywords
	if keywords == nil {
		keywords = []string{}
	}
	item, err := create.SetRead(params.Flags.Seen).SetAnswered(params.Flags.Answered).SetFlagged(params.Flags.Flagged).SetImapDeleted(params.Flags.Deleted).SetDraft(params.Flags.Draft).SetKeywords(keywords).Save(ctx)
	if err != nil {
		return nil, err
	}
	return item, nil
}

// addUsedBytes increments used_bytes; with enforceQuota the increment is a
// single conditional UPDATE that fails with ErrOverQuota unless the new total
// fits within quota_bytes, so the check and the write cannot race.
func addUsedBytes(ctx context.Context, client *ent.Client, mailboxID string, size int64, enforceQuota bool) error {
	if !enforceQuota {
		_, err := client.Mailbox.UpdateOneID(mailboxID).AddUsedBytes(size).Save(ctx)
		return err
	}
	n, err := client.Mailbox.Update().
		Where(
			mailbox.IDEQ(mailboxID),
			mailbox.Or(
				mailbox.QuotaBytesLTE(0),
				func(s *sql.Selector) {
					s.Where(sql.P(func(b *sql.Builder) {
						b.Ident(s.C(mailbox.FieldUsedBytes)).WriteString(" + ").Arg(size).WriteString(" <= ").Ident(s.C(mailbox.FieldQuotaBytes))
					}))
				},
			),
		).
		AddUsedBytes(size).
		Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		if _, err := client.Mailbox.Get(ctx, mailboxID); err != nil {
			return err
		}
		return ErrOverQuota
	}
	return nil
}

func allocateFolderUID(ctx context.Context, client *ent.Client, folderID string) (uint32, int64, error) {
	updated, err := client.Folder.UpdateOneID(folderID).AddUIDNext(1).AddHighestModSeq(1).Save(ctx)
	if err != nil {
		return 0, 0, err
	}
	return updated.UIDNext - 1, updated.HighestModSeq, nil
}

func allocateLabelUID(ctx context.Context, client *ent.Client, labelID string) (uint32, int64, error) {
	updated, err := client.Label.UpdateOneID(labelID).AddUIDNext(1).AddHighestModSeq(1).Save(ctx)
	if err != nil {
		return 0, 0, err
	}
	return updated.UIDNext - 1, updated.HighestModSeq, nil
}

func (s *Store) Move(ctx context.Context, item *ent.MailboxMessage, folderID string) (*ent.MailboxMessage, error) {
	var moved *ent.MailboxMessage
	err := s.write(ctx, func(m *mailTx) error {
		current, err := m.MailboxMessage.Get(ctx, item.ID)
		if err != nil {
			return err
		}
		restored := current.DeletedAt != nil
		if !restored && current.FolderID == folderID {
			moved = current
			return nil
		}
		if restored {
			size, err := messageSize(ctx, m.Client, current.MessageID)
			if err != nil {
				return err
			}
			if err := addUsedBytes(ctx, m.Client, current.MailboxID, size, false); err != nil {
				return err
			}
		} else {
			if _, err := m.stamp(ctx, FolderContainer(current.FolderID), ChangeExpunge, []Change{{MailboxID: current.MailboxID, UID: current.UID}}); err != nil {
				return err
			}
		}
		uid, seq, err := allocateFolderUID(ctx, m.Client, folderID)
		if err != nil {
			return err
		}
		moved, err = m.MailboxMessage.UpdateOneID(current.ID).SetFolderID(folderID).SetUID(uid).SetModSeq(seq).SetImapDeleted(false).ClearDeletedAt().Save(ctx)
		if err != nil {
			return err
		}
		m.changes = append(m.changes, Change{MailboxID: current.MailboxID, Container: FolderContainer(folderID), UID: uid, Kind: ChangeExists})
		return m.moveLabels(ctx, current, restored)
	}, item.MailboxID)
	return moved, err
}

func (s *Store) MoveToFolderName(ctx context.Context, item *ent.MailboxMessage, name string) (*ent.MailboxMessage, error) {
	target, err := s.FolderByName(ctx, item.MailboxID, name)
	if err != nil {
		return nil, err
	}
	return s.Move(ctx, item, target.ID)
}

func (s *Store) SoftDelete(ctx context.Context, item *ent.MailboxMessage) error {
	return s.SoftDeleteMany(ctx, []*ent.MailboxMessage{item})
}

func (s *Store) SoftDeleteMany(ctx context.Context, items []*ent.MailboxMessage) error {
	byMailbox := map[string][]*ent.MailboxMessage{}
	order := []string{}
	for _, item := range items {
		if item.DeletedAt != nil {
			continue
		}
		if _, ok := byMailbox[item.MailboxID]; !ok {
			order = append(order, item.MailboxID)
		}
		byMailbox[item.MailboxID] = append(byMailbox[item.MailboxID], item)
	}
	for _, mailboxID := range order {
		if err := s.softDeleteBatch(ctx, mailboxID, byMailbox[mailboxID]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Replace(ctx context.Context, old *ent.MailboxMessage, params Attach) (*ent.MailboxMessage, error) {
	var item *ent.MailboxMessage
	err := s.write(ctx, func(m *mailTx) error {
		if err := m.softDelete(ctx, old.MailboxID, []string{old.ID}); err != nil {
			return err
		}
		var err error
		item, err = attachInTx(ctx, m.Client, params)
		return err
	}, old.MailboxID, params.MailboxID)
	if err != nil {
		return nil, err
	}
	s.NotifyAttached(ctx, params, item)
	return item, nil
}

func (s *Store) softDeleteBatch(ctx context.Context, mailboxID string, items []*ent.MailboxMessage) error {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return s.write(ctx, func(m *mailTx) error {
		for batch := range slices.Chunk(ids, batchSize) {
			if err := m.softDelete(ctx, mailboxID, batch); err != nil {
				return err
			}
		}
		return nil
	}, mailboxID)
}

func (m *mailTx) softDelete(ctx context.Context, mailboxID string, ids []string) error {
	live, err := m.MailboxMessage.Query().Where(mailboxmessage.MailboxIDEQ(mailboxID), mailboxmessage.IDIn(ids...), mailboxmessage.DeletedAtIsNil()).
		Select(mailboxmessage.FieldID, mailboxmessage.FieldMailboxID, mailboxmessage.FieldFolderID, mailboxmessage.FieldMessageID, mailboxmessage.FieldUID).All(ctx)
	if err != nil || len(live) == 0 {
		return err
	}
	links, err := m.MailboxMessageLabel.Query().Where(mailboxmessagelabel.MailboxMessageIDIn(ids...)).All(ctx)
	if err != nil {
		return err
	}
	items := map[string]*ent.MailboxMessage{}
	groups := map[string][]string{}
	var messageIDs []string
	for _, item := range live {
		items[item.ID] = item
		groups[item.FolderID] = append(groups[item.FolderID], item.ID)
		messageIDs = append(messageIDs, item.MessageID)
	}
	for id, group := range groups {
		var events []Change
		for _, itemID := range group {
			events = append(events, Change{MailboxID: mailboxID, UID: items[itemID].UID})
		}
		seq, err := m.stamp(ctx, FolderContainer(id), ChangeExpunge, events)
		if err != nil {
			return err
		}
		if err := m.MailboxMessage.Update().Where(mailboxmessage.IDIn(group...)).SetDeletedAt(time.Now()).SetModSeq(seq).Exec(ctx); err != nil {
			return err
		}
	}
	if err := m.stampLabels(ctx, links, items, ChangeExpunge); err != nil {
		return err
	}
	sizes, err := messageSizes(ctx, m.Client, messageIDs)
	if err != nil {
		return err
	}
	var freed int64
	for _, id := range messageIDs {
		freed += sizes[id]
	}
	return m.Mailbox.UpdateOneID(mailboxID).AddUsedBytes(-freed).Exec(ctx)
}

const batchSize = 500

func DeleteLabelLinks(ctx context.Context, client *ent.Client, mailboxMessageIDs []string) error {
	for start := 0; start < len(mailboxMessageIDs); start += batchSize {
		chunk := mailboxMessageIDs[start:min(start+batchSize, len(mailboxMessageIDs))]
		if _, err := client.MailboxMessageLabel.Delete().Where(mailboxmessagelabel.MailboxMessageIDIn(chunk...)).Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

func messageSizes(ctx context.Context, client *ent.Client, messageIDs []string) (map[string]int64, error) {
	sizes := make(map[string]int64, len(messageIDs))
	for start := 0; start < len(messageIDs); start += batchSize {
		chunk := messageIDs[start:min(start+batchSize, len(messageIDs))]
		rows, err := client.Message.Query().Where(message.IDIn(chunk...)).Select(message.FieldID, message.FieldSizeBytes).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			sizes[row.ID] = row.SizeBytes
		}
	}
	return sizes, nil
}

func (s *Store) SetFlags(ctx context.Context, item *ent.MailboxMessage, flags Flags) (*ent.MailboxMessage, error) {
	return s.UpdateFlags(ctx, item, func(f *Flags) { *f = flags })
}

func (s *Store) UpdateFlags(ctx context.Context, item *ent.MailboxMessage, change func(*Flags)) (*ent.MailboxMessage, error) {
	results, err := s.ChangeMessageFlags(ctx, item.MailboxID, []string{item.ID}, FlagCondition{}, change)
	if err != nil {
		return nil, err
	}
	if result, ok := results[item.ID]; ok {
		return result.Item.Unwrap(), nil
	}
	return s.client.MailboxMessage.Query().Where(mailboxmessage.IDEQ(item.ID), mailboxmessage.DeletedAtIsNil()).Only(ctx)
}

func (s *Store) CopyToFolder(ctx context.Context, item *ent.MailboxMessage, target *ent.Folder, removeSource bool) (*ent.MailboxMessage, error) {
	var copied *ent.MailboxMessage
	err := s.write(ctx, func(m *mailTx) error {
		current, err := m.MailboxMessage.Get(ctx, item.ID)
		if err != nil {
			return err
		}
		copied, err = copyToFolderInTx(ctx, m.Client, current, target)
		if err != nil {
			return err
		}
		if err := m.moveLabels(ctx, copied, true); err != nil {
			return err
		}
		if removeSource {
			return m.softDelete(ctx, current.MailboxID, []string{current.ID})
		}
		return nil
	}, item.MailboxID, target.MailboxID)
	if err != nil {
		return nil, err
	}
	s.notifier.Publish(ctx, Change{MailboxID: copied.MailboxID, Container: FolderContainer(copied.FolderID), Kind: ChangeExists, UID: copied.UID})
	return copied, nil
}

func copyToFolderInTx(ctx context.Context, client *ent.Client, item *ent.MailboxMessage, target *ent.Folder) (*ent.MailboxMessage, error) {
	size, err := messageSize(ctx, client, item.MessageID)
	if err != nil {
		return nil, err
	}
	existing, err := client.MailboxMessage.Query().Where(mailboxmessage.MailboxIDEQ(target.MailboxID), mailboxmessage.MessageIDEQ(item.MessageID)).Only(ctx)
	var copied *ent.MailboxMessage
	switch {
	case err == nil && existing.DeletedAt == nil:
		return nil, ErrAlreadyInMailbox
	case err == nil:
		copied, err = reviveInTx(ctx, client, existing, target.ID, FlagsOf(item), size)
	case ent.IsNotFound(err):
		copied, err = attachInTx(ctx, client, Attach{
			MailboxID:       target.MailboxID,
			MessageID:       item.MessageID,
			FolderID:        target.ID,
			SizeBytes:       size,
			OriginalRcpt:    item.OriginalRcpt,
			BaseRcpt:        item.BaseRcpt,
			PlusTag:         item.PlusTag,
			ResolvedRouteID: item.ResolvedRouteID,
			Flags:           FlagsOf(item),
			EnforceQuota:    true,
		})
	}
	if err != nil {
		return nil, err
	}
	return copied, nil
}

func reviveInTx(ctx context.Context, client *ent.Client, item *ent.MailboxMessage, folderID string, flags Flags, size int64) (*ent.MailboxMessage, error) {
	uid, seq, err := allocateFolderUID(ctx, client, folderID)
	if err != nil {
		return nil, err
	}
	revived, err := applyFlags(client.MailboxMessage.UpdateOneID(item.ID).SetFolderID(folderID).SetUID(uid).SetModSeq(seq).ClearDeletedAt(), flags).Save(ctx)
	if err != nil {
		return nil, err
	}
	if err := addUsedBytes(ctx, client, item.MailboxID, size, true); err != nil {
		return nil, err
	}
	return revived, nil
}

func (s *Store) SetFlagsMany(ctx context.Context, items []*ent.MailboxMessage, flags Flags) error {
	groups := map[string][]string{}
	for _, item := range items {
		groups[item.MailboxID] = append(groups[item.MailboxID], item.ID)
	}
	for mailboxID, ids := range groups {
		if _, err := s.ChangeMessageFlags(ctx, mailboxID, ids, FlagCondition{}, func(f *Flags) { *f = flags }); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) AddLabel(ctx context.Context, item *ent.MailboxMessage, labelID string) (*ent.MailboxMessageLabel, error) {
	var link *ent.MailboxMessageLabel
	err := s.write(ctx, func(m *mailTx) error {
		if _, err := m.MailboxMessage.Query().Where(mailboxmessage.IDEQ(item.ID), mailboxmessage.DeletedAtIsNil()).OnlyID(ctx); err != nil {
			return err
		}
		var err error
		link, err = m.MailboxMessageLabel.Query().Where(mailboxmessagelabel.MailboxMessageIDEQ(item.ID), mailboxmessagelabel.LabelIDEQ(labelID)).Only(ctx)
		if !ent.IsNotFound(err) {
			return err
		}
		uid, seq, err := allocateLabelUID(ctx, m.Client, labelID)
		if err != nil {
			return err
		}
		link, err = m.MailboxMessageLabel.Create().SetMailboxMessageID(item.ID).SetLabelID(labelID).SetUID(uid).SetModSeq(seq).Save(ctx)
		if err != nil {
			return err
		}
		m.changes = append(m.changes, Change{MailboxID: item.MailboxID, Container: LabelContainer(labelID), Kind: ChangeExists, UID: uid})
		return nil
	}, item.MailboxID)
	return link, err
}

func (s *Store) RemoveLabel(ctx context.Context, item *ent.MailboxMessage, labelID string) error {
	return s.write(ctx, func(m *mailTx) error {
		link, err := m.MailboxMessageLabel.Query().Where(mailboxmessagelabel.MailboxMessageIDEQ(item.ID), mailboxmessagelabel.LabelIDEQ(labelID)).Only(ctx)
		if ent.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := m.MailboxMessageLabel.DeleteOneID(link.ID).Exec(ctx); err != nil {
			return err
		}
		current, err := m.MailboxMessage.Get(ctx, item.ID)
		if err != nil || current.DeletedAt != nil {
			return err
		}
		_, err = m.stamp(ctx, LabelContainer(labelID), ChangeExpunge, []Change{{MailboxID: item.MailboxID, UID: link.UID}})
		return err
	}, item.MailboxID)
}

func (s *Store) LabelByName(ctx context.Context, mailboxID string, name string) (*ent.Label, error) {
	return s.client.Label.Query().Where(label.MailboxIDEQ(mailboxID), label.NameEQ(name)).Only(ctx)
}

func (s *Store) RecomputeUsedBytes(ctx context.Context, mailboxID string) (int64, error) {
	items, err := s.client.MailboxMessage.Query().Where(mailboxmessage.MailboxIDEQ(mailboxID), mailboxmessage.DeletedAtIsNil()).All(ctx)
	if err != nil {
		return 0, err
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.MessageID)
	}
	sizes, err := messageSizes(ctx, s.client, ids)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, id := range ids {
		total += sizes[id]
	}
	if _, err := s.client.Mailbox.UpdateOneID(mailboxID).SetUsedBytes(total).Save(ctx); err != nil {
		return 0, err
	}
	return total, nil
}

func messageSize(ctx context.Context, client *ent.Client, messageID string) (int64, error) {
	msg, err := client.Message.Query().Where(message.IDEQ(messageID)).Select(message.FieldSizeBytes).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return 0, nil
		}
		return 0, err
	}
	return msg.SizeBytes, nil
}

func OverQuota(mbox *ent.Mailbox) bool {
	if mbox == nil || mbox.QuotaBytes <= 0 {
		return false
	}
	return mbox.UsedBytes >= mbox.QuotaBytes
}

func OverQuotaWith(mbox *ent.Mailbox, additional int64) bool {
	if mbox == nil || mbox.QuotaBytes <= 0 {
		return false
	}
	return mbox.UsedBytes+additional > mbox.QuotaBytes
}

func (s *Store) PurgeMailbox(ctx context.Context, mailboxID string) error {
	items, err := s.client.MailboxMessage.Query().Where(mailboxmessage.MailboxIDEQ(mailboxID)).Select(mailboxmessage.FieldID).All(ctx)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	if err := DeleteLabelLinks(ctx, s.client, ids); err != nil {
		return err
	}
	if _, err := s.client.MailboxMessage.Delete().Where(mailboxmessage.MailboxIDEQ(mailboxID)).Exec(ctx); err != nil {
		return err
	}
	if _, err := s.client.Label.Delete().Where(label.MailboxIDEQ(mailboxID)).Exec(ctx); err != nil {
		return err
	}
	if _, err := s.client.Folder.Delete().Where(folder.MailboxIDEQ(mailboxID)).Exec(ctx); err != nil {
		return err
	}
	err = s.client.Mailbox.DeleteOneID(mailboxID).Exec(ctx)
	if ent.IsNotFound(err) {
		return nil
	}
	return err
}

func (s *Store) MailboxOverQuota(ctx context.Context, mailboxID string, additional int64) (bool, error) {
	mbox, err := s.client.Mailbox.Query().Where(mailbox.IDEQ(mailboxID)).Only(ctx)
	if err != nil {
		return false, err
	}
	return OverQuotaWith(mbox, additional), nil
}

func (s *Store) ActiveMessagesInFolder(ctx context.Context, folderID string) ([]*ent.MailboxMessage, error) {
	return s.client.MailboxMessage.Query().Where(mailboxmessage.FolderIDEQ(folderID), mailboxmessage.DeletedAtIsNil()).Order(mailboxmessage.ByUID()).All(ctx)
}

func (s *Store) BackfillUIDs(ctx context.Context) error {
	folders, err := s.client.Folder.Query().All(ctx)
	if err != nil {
		return err
	}
	for _, item := range folders {
		if err := s.backfillFolder(ctx, item); err != nil {
			return fmt.Errorf("backfill folder %s: %w", item.ID, err)
		}
	}
	labels, err := s.client.Label.Query().All(ctx)
	if err != nil {
		return err
	}
	for _, item := range labels {
		if err := s.backfillLabel(ctx, item); err != nil {
			return fmt.Errorf("backfill label %s: %w", item.ID, err)
		}
	}
	return nil
}

func (s *Store) backfillFolder(ctx context.Context, item *ent.Folder) error {
	messages, err := s.client.MailboxMessage.Query().Where(mailboxmessage.FolderIDEQ(item.ID), mailboxmessage.UIDEQ(0)).Order(mailboxmessage.ByCreatedAt(), mailboxmessage.ByID()).All(ctx)
	if err != nil {
		return err
	}
	next := item.UIDNext
	if next == 0 {
		next = 1
	}
	for _, msg := range messages {
		if _, err := s.client.MailboxMessage.UpdateOneID(msg.ID).SetUID(next).Save(ctx); err != nil {
			return err
		}
		next++
	}
	update := s.client.Folder.UpdateOneID(item.ID).SetUIDNext(next)
	if item.UIDValidity == 0 {
		update.SetUIDValidity(NewUIDValidity())
	}
	_, err = update.Save(ctx)
	return err
}

func (s *Store) backfillLabel(ctx context.Context, item *ent.Label) error {
	links, err := s.client.MailboxMessageLabel.Query().Where(mailboxmessagelabel.LabelIDEQ(item.ID), mailboxmessagelabel.UIDEQ(0)).Order(mailboxmessagelabel.ByCreatedAt(), mailboxmessagelabel.ByID()).All(ctx)
	if err != nil {
		return err
	}
	next := item.UIDNext
	if next == 0 {
		next = 1
	}
	for _, link := range links {
		if _, err := s.client.MailboxMessageLabel.UpdateOneID(link.ID).SetUID(next).Save(ctx); err != nil {
			return err
		}
		next++
	}
	update := s.client.Label.UpdateOneID(item.ID).SetUIDNext(next)
	if item.UIDValidity == 0 {
		update.SetUIDValidity(NewUIDValidity())
	}
	_, err = update.Save(ctx)
	return err
}

func (s *Store) RecomputeAllUsedBytes(ctx context.Context) error {
	mailboxes, err := s.client.Mailbox.Query().Select(mailbox.FieldID).All(ctx)
	if err != nil {
		return err
	}
	for _, mbox := range mailboxes {
		if _, err := s.RecomputeUsedBytes(ctx, mbox.ID); err != nil {
			return err
		}
	}
	return nil
}
