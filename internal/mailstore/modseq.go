package mailstore

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/zephyraoss/haitatsu/internal/database/ent"
	"github.com/zephyraoss/haitatsu/internal/database/ent/expunge"
	"github.com/zephyraoss/haitatsu/internal/database/ent/folder"
	"github.com/zephyraoss/haitatsu/internal/database/ent/label"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailboxmessage"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailboxmessagelabel"
)

type mailTx struct {
	*ent.Client
	changes []Change
}

func (s *Store) write(ctx context.Context, fn func(*mailTx) error, mailboxIDs ...string) error {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	slices.Sort(mailboxIDs)
	for _, id := range slices.Compact(mailboxIDs) {
		if err := LockMailbox(ctx, tx, id); err != nil {
			return err
		}
	}
	m := &mailTx{Client: tx.Client()}
	if err := fn(m); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, event := range m.changes {
		s.notifier.Publish(ctx, event)
	}
	return nil
}

func (m *mailTx) stamp(ctx context.Context, key string, kind ChangeKind, events []Change) (int64, error) {
	var seq int64
	if id, ok := strings.CutPrefix(key, "folder:"); ok {
		row, err := m.Folder.UpdateOneID(id).AddHighestModSeq(1).Save(ctx)
		if err != nil {
			return 0, err
		}
		seq = row.HighestModSeq
	} else {
		row, err := m.Label.UpdateOneID(strings.TrimPrefix(key, "label:")).AddHighestModSeq(1).Save(ctx)
		if err != nil {
			return 0, err
		}
		seq = row.HighestModSeq
	}
	var tombstones []*ent.ExpungeCreate
	for _, event := range events {
		event.Kind, event.Container = kind, key
		m.changes = append(m.changes, event)
		if kind == ChangeExpunge {
			tombstones = append(tombstones, m.Expunge.Create().SetContainer(key).SetUID(event.UID).SetModSeq(seq))
		}
	}
	for batch := range slices.Chunk(tombstones, 150) {
		if err := m.Expunge.CreateBulk(batch...).Exec(ctx); err != nil {
			return 0, err
		}
	}
	return seq, nil
}

func (m *mailTx) stampLabels(ctx context.Context, links []*ent.MailboxMessageLabel, items map[string]*ent.MailboxMessage, kind ChangeKind) error {
	groups := make(map[string][]*ent.MailboxMessageLabel)
	for _, link := range links {
		if items[link.MailboxMessageID] != nil {
			groups[link.LabelID] = append(groups[link.LabelID], link)
		}
	}
	for id, group := range groups {
		var events []Change
		var ids []string
		for _, link := range group {
			item := items[link.MailboxMessageID]
			events = append(events, Change{MailboxID: item.MailboxID, UID: link.UID, Flags: FlagsOf(item).List()})
			ids = append(ids, link.ID)
		}
		seq, err := m.stamp(ctx, LabelContainer(id), kind, events)
		if err != nil {
			return err
		}
		if err := m.MailboxMessageLabel.Update().Where(mailboxmessagelabel.IDIn(ids...)).SetModSeq(seq).Exec(ctx); err != nil {
			return err
		}
		for _, link := range group {
			link.ModSeq = seq
		}
	}
	return nil
}

func (m *mailTx) moveLabels(ctx context.Context, item *ent.MailboxMessage, restored bool) error {
	if !restored && !item.ImapDeleted {
		return nil
	}
	links, err := m.MailboxMessageLabel.Query().Where(mailboxmessagelabel.MailboxMessageIDEQ(item.ID)).All(ctx)
	if err != nil {
		return err
	}
	if !restored {
		item.ImapDeleted = false
		return m.stampLabels(ctx, links, map[string]*ent.MailboxMessage{item.ID: item}, ChangeFlags)
	}
	for _, link := range links {
		uid, seq, err := allocateLabelUID(ctx, m.Client, link.LabelID)
		if err != nil {
			return err
		}
		if err := m.MailboxMessageLabel.UpdateOneID(link.ID).SetUID(uid).SetModSeq(seq).Exec(ctx); err != nil {
			return err
		}
		m.changes = append(m.changes, Change{MailboxID: item.MailboxID, Container: LabelContainer(link.LabelID), UID: uid, Kind: ChangeExists})
	}
	return nil
}

func (s *Store) PruneExpunges(ctx context.Context, cutoff time.Time) error {
	for {
		tx, err := s.client.Tx(ctx)
		if err != nil {
			return err
		}
		n, err := pruneExpunges(ctx, tx.Client(), cutoff)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if n < batchSize {
			return nil
		}
	}
}

func pruneExpunges(ctx context.Context, client *ent.Client, cutoff time.Time) (int, error) {
	rows, err := client.Expunge.Query().Where(expunge.CreatedAtLT(cutoff)).Order(expunge.ByCreatedAt()).Limit(batchSize).All(ctx)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	floors := map[string]int64{}
	var ids []string
	for _, row := range rows {
		floors[row.Container] = max(floors[row.Container], row.ModSeq)
		ids = append(ids, row.ID)
	}
	for key, floor := range floors {
		if id, ok := strings.CutPrefix(key, "folder:"); ok {
			err = client.Folder.Update().Where(folder.IDEQ(id), folder.ModSeqFloorLT(floor)).SetModSeqFloor(floor).Exec(ctx)
		} else {
			err = client.Label.Update().Where(label.IDEQ(strings.TrimPrefix(key, "label:")), label.ModSeqFloorLT(floor)).SetModSeqFloor(floor).Exec(ctx)
		}
		if err != nil {
			return 0, err
		}
	}
	return client.Expunge.Delete().Where(expunge.IDIn(ids...)).Exec(ctx)
}

type FlagCondition struct {
	Container      string
	UIDs           map[string]uint32
	UnchangedSince *uint64
}

type FlagResult struct {
	Item     *ent.MailboxMessage
	ModSeq   int64
	Conflict bool
}

func (s *Store) ChangeMessageFlags(ctx context.Context, mailboxID string, ids []string, condition FlagCondition, change func(*Flags)) (map[string]FlagResult, error) {
	results := make(map[string]FlagResult, len(ids))
	if len(ids) == 0 {
		return results, nil
	}
	err := s.write(ctx, func(m *mailTx) error {
		for batch := range slices.Chunk(ids, batchSize) {
			if err := m.changeFlags(ctx, mailboxID, batch, condition, change, results); err != nil {
				return err
			}
		}
		return nil
	}, mailboxID)
	return results, err
}

func (m *mailTx) changeFlags(ctx context.Context, mailboxID string, ids []string, condition FlagCondition, change func(*Flags), results map[string]FlagResult) error {
	rows, err := m.MailboxMessage.Query().Where(mailboxmessage.MailboxIDEQ(mailboxID), mailboxmessage.IDIn(ids...), mailboxmessage.DeletedAtIsNil()).All(ctx)
	if err != nil {
		return err
	}
	links, err := m.MailboxMessageLabel.Query().Where(mailboxmessagelabel.MailboxMessageIDIn(ids...)).All(ctx)
	if err != nil {
		return err
	}
	selected := map[string]*ent.MailboxMessageLabel{}
	for _, link := range links {
		if LabelContainer(link.LabelID) == condition.Container {
			selected[link.MailboxMessageID] = link
		}
	}
	type groupKey struct{ folder, flags string }
	groups := map[groupKey][]*ent.MailboxMessage{}
	changed := map[string]*ent.MailboxMessage{}
	for _, item := range rows {
		key, uid, seq := FolderContainer(item.FolderID), item.UID, item.ModSeq
		if link := selected[item.ID]; link != nil {
			key, uid, seq = condition.Container, link.UID, link.ModSeq
		}
		if condition.Container != "" && (key != condition.Container || uid != condition.UIDs[item.ID]) {
			continue
		}
		conflict := condition.UnchangedSince != nil && uint64(seq) > *condition.UnchangedSince
		results[item.ID] = FlagResult{Item: item, ModSeq: seq, Conflict: conflict}
		if conflict {
			continue
		}
		flags := FlagsOf(item)
		change(&flags)
		if slices.Equal(flags.List(), FlagsOf(item).List()) {
			continue
		}
		item.Read, item.Answered, item.Flagged, item.ImapDeleted, item.Draft, item.Keywords = flags.Seen, flags.Answered, flags.Flagged, flags.Deleted, flags.Draft, flags.Keywords
		k := groupKey{item.FolderID, strings.Join(flags.List(), "\x00")}
		groups[k] = append(groups[k], item)
		changed[item.ID] = item
	}
	for key, group := range groups {
		flags := FlagsOf(group[0])
		var events []Change
		var itemIDs []string
		for _, item := range group {
			events = append(events, Change{MailboxID: mailboxID, UID: item.UID, Flags: flags.List()})
			itemIDs = append(itemIDs, item.ID)
		}
		seq, err := m.stamp(ctx, FolderContainer(key.folder), ChangeFlags, events)
		if err != nil {
			return err
		}
		if flags.Keywords == nil {
			flags.Keywords = []string{}
		}
		if err := m.MailboxMessage.Update().Where(mailboxmessage.IDIn(itemIDs...)).SetModSeq(seq).
			SetRead(flags.Seen).SetAnswered(flags.Answered).SetFlagged(flags.Flagged).SetImapDeleted(flags.Deleted).SetDraft(flags.Draft).SetKeywords(flags.Keywords).Exec(ctx); err != nil {
			return err
		}
		for _, item := range group {
			item.ModSeq = seq
		}
	}
	if err := m.stampLabels(ctx, links, changed, ChangeFlags); err != nil {
		return err
	}
	for id, item := range changed {
		seq := item.ModSeq
		if link := selected[id]; link != nil {
			seq = link.ModSeq
		}
		results[id] = FlagResult{Item: item, ModSeq: seq}
	}
	return nil
}
