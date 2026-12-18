package imapserver

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2"
	goimapserver "github.com/emersion/go-imap/v2/imapserver"

	"github.com/zephyraoss/haitatsu/internal/database/ent"
	"github.com/zephyraoss/haitatsu/internal/database/ent/expunge"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailboxmessage"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailboxmessagelabel"
	"github.com/zephyraoss/haitatsu/internal/mailstore"
)

const staleViewInterval = 30 * time.Second

type container struct {
	name        string
	folder      *ent.Folder
	label       *ent.Label
	uidValidity uint32
	uidNext     uint32
	key         string
}

func (c container) isLabel() bool { return c.label != nil }

func (c container) highest() uint64 {
	if c.isLabel() {
		return uint64(c.label.HighestModSeq)
	}
	return uint64(c.folder.HighestModSeq)
}

func (c container) floor() uint64 {
	if c.isLabel() {
		return uint64(c.label.ModSeqFloor)
	}
	return uint64(c.folder.ModSeqFloor)
}

type entry struct {
	uid       uint32
	modSeq    uint64
	itemID    string
	messageID string
	flags     mailstore.Flags
	gone      bool
}

type view struct {
	container        container
	entries          []entry
	lastSync         time.Time
	changes          <-chan mailstore.Change
	cancel           func()
	pendingGoneSince uint64
	pendingExists    bool
	pendingFlags     map[uint32]bool
}

func (v *view) index(uid uint32) (int, bool) {
	return slices.BinarySearchFunc(v.entries, uid, func(item entry, uid uint32) int { return cmp.Compare(item.uid, uid) })
}

func (v *view) selected(numSet imap.NumSet) []int {
	var indexes []int
	switch set := numSet.(type) {
	case imap.SeqSet:
		for index := range v.entries {
			if (&set).Contains(uint32(index + 1)) {
				indexes = append(indexes, index)
			}
		}
		if set.Dynamic() && len(v.entries) > 0 && !slices.Contains(indexes, len(v.entries)-1) {
			indexes = append(indexes, len(v.entries)-1)
		}
	case imap.UIDSet:
		for index, item := range v.entries {
			if set.Contains(imap.UID(item.uid)) {
				indexes = append(indexes, index)
			}
		}
		if set.Dynamic() && len(v.entries) > 0 && !slices.Contains(indexes, len(v.entries)-1) {
			indexes = append(indexes, len(v.entries)-1)
		}
	}
	slices.Sort(indexes)
	return slices.Compact(indexes)
}

func (v *view) drainChanges() bool {
	changed := false
	for {
		select {
		case <-v.changes:
			changed = true
		default:
			return changed
		}
	}
}

var entryFields = []string{mailboxmessage.FieldID, mailboxmessage.FieldUID, mailboxmessage.FieldMessageID,
	mailboxmessage.FieldModSeq, mailboxmessage.FieldRead, mailboxmessage.FieldAnswered, mailboxmessage.FieldFlagged,
	mailboxmessage.FieldImapDeleted, mailboxmessage.FieldDraft, mailboxmessage.FieldKeywords}

func (s *session) loadEntries(ctx context.Context, c container, since uint64) ([]entry, error) {
	if c.isLabel() {
		return s.loadLabelEntries(ctx, c.label.ID, since)
	}
	q := s.client.MailboxMessage.Query().Where(mailboxmessage.FolderIDEQ(c.folder.ID), mailboxmessage.DeletedAtIsNil())
	if since == 0 {
		q.Order(mailboxmessage.ByUID())
	} else {
		q.Where(mailboxmessage.ModSeqGT(int64(since)))
	}
	items, err := q.Select(entryFields...).All(ctx)
	if err != nil {
		return nil, err
	}
	entries := make([]entry, 0, len(items))
	for _, item := range items {
		entries = append(entries, entry{uid: item.UID, modSeq: uint64(item.ModSeq), itemID: item.ID, messageID: item.MessageID, flags: mailstore.FlagsOf(item)})
	}
	return entries, nil
}

func (s *session) loadLabelEntries(ctx context.Context, labelID string, since uint64) ([]entry, error) {
	q := s.client.MailboxMessageLabel.Query().Where(mailboxmessagelabel.LabelIDEQ(labelID))
	if since == 0 {
		q.Order(mailboxmessagelabel.ByUID())
	} else {
		q.Where(mailboxmessagelabel.ModSeqGT(int64(since)))
	}
	links, err := q.Select(mailboxmessagelabel.FieldMailboxMessageID, mailboxmessagelabel.FieldUID, mailboxmessagelabel.FieldModSeq).All(ctx)
	if err != nil {
		return nil, err
	}
	if len(links) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(links))
	for _, link := range links {
		ids = append(ids, link.MailboxMessageID)
	}
	items := map[string]*ent.MailboxMessage{}
	for start := 0; start < len(ids); start += 500 {
		end := min(start+500, len(ids))
		batch, err := s.client.MailboxMessage.Query().Where(mailboxmessage.IDIn(ids[start:end]...), mailboxmessage.DeletedAtIsNil()).Select(entryFields...).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, item := range batch {
			items[item.ID] = item
		}
	}
	entries := make([]entry, 0, len(links))
	for _, link := range links {
		item, ok := items[link.MailboxMessageID]
		if !ok {
			continue
		}
		entries = append(entries, entry{uid: link.UID, modSeq: uint64(link.ModSeq), itemID: item.ID, messageID: item.MessageID, flags: mailstore.FlagsOf(item)})
	}
	return entries, nil
}

type updateWriter interface {
	WriteRemoval(seqNum uint32, uid imap.UID) error
	WriteNumMessages(n uint32) error
	WriteMessageFlagsModSeq(seqNum uint32, uid imap.UID, flags []imap.Flag, modSeq uint64) error
}

type syncMode struct {
	expunge    bool
	exists     bool
	force      bool
	deferFlags bool
}

func (s *session) currentContainer(ctx context.Context) (container, error) {
	c := s.view.container
	var err error
	if c.isLabel() {
		c.label, err = s.client.Label.Get(ctx, c.label.ID)
		if err == nil {
			c.uidNext = c.label.UIDNext
		}
	} else {
		c.folder, err = s.client.Folder.Get(ctx, c.folder.ID)
		if err == nil {
			c.uidNext = c.folder.UIDNext
		}
	}
	return c, err
}

func (s *session) expungedSince(ctx context.Context, since uint64) ([]*ent.Expunge, bool, error) {
	rows, err := s.client.Expunge.Query().Where(expunge.ContainerEQ(s.view.container.key), expunge.ModSeqGT(int64(since))).Select(expunge.FieldUID).All(ctx)
	if err != nil {
		return nil, false, err
	}
	c, err := s.currentContainer(ctx)
	if err != nil {
		return nil, false, err
	}
	return rows, since >= c.floor(), nil
}

func (s *session) refresh(ctx context.Context, appendNew bool) error {
	v := s.view
	since := v.container.highest()
	c, err := s.currentContainer(ctx)
	if err != nil {
		return err
	}
	if c.highest() == since {
		return nil
	}
	removed, complete, err := s.expungedSince(ctx, since)
	if err != nil {
		return err
	}
	if !complete {
		since = 0
	}
	fresh, err := s.loadEntries(ctx, c, since)
	if err != nil {
		return err
	}
	if since == 0 {
		for i := range v.entries {
			v.entries[i].gone = true
		}
	} else {
		slices.SortFunc(fresh, func(a, b entry) int { return cmp.Compare(a.uid, b.uid) })
	}
	v.pendingExists = false
	for _, item := range fresh {
		i, ok := v.index(item.uid)
		if !ok {
			if appendNew {
				v.entries = append(v.entries, item)
			} else {
				v.pendingExists = true
			}
			continue
		}
		if item.modSeq != v.entries[i].modSeq {
			v.pendingFlags[item.uid] = true
		}
		v.entries[i] = item
	}
	for _, gone := range removed {
		if i, ok := v.index(gone.UID); ok {
			v.entries[i].gone = true
			if v.pendingGoneSince == 0 {
				v.pendingGoneSince = v.container.highest()
			}
		}
	}
	if since == 0 && v.pendingGoneSince == 0 && slices.ContainsFunc(v.entries, func(e entry) bool { return e.gone }) {
		v.pendingGoneSince = v.container.highest()
	}
	if !v.pendingExists {
		v.container = c
	}
	return nil
}

func (s *session) resync(ctx context.Context, w updateWriter, mode syncMode) error {
	v := s.view
	if v == nil {
		return nil
	}
	before := len(v.entries)
	if v.drainChanges() || mode.force || (mode.exists && v.pendingExists) || time.Since(v.lastSync) >= staleViewInterval {
		if err := s.refresh(ctx, mode.exists && w != nil); err != nil {
			return err
		}
		v.lastSync = time.Now()
	}
	appended := len(v.entries) > before
	if v.pendingGoneSince != 0 && mode.expunge && w != nil {
		live := v.entries[:0]
		for _, item := range v.entries {
			if item.gone {
				if err := w.WriteRemoval(uint32(len(live)+1), imap.UID(item.uid)); err != nil {
					return err
				}
				delete(v.pendingFlags, item.uid)
				continue
			}
			live = append(live, item)
		}
		v.entries = live
		v.pendingGoneSince = 0
	}
	if appended {
		if err := w.WriteNumMessages(uint32(len(v.entries))); err != nil {
			return err
		}
	}
	if mode.exists && !mode.deferFlags && w != nil {
		for uid := range v.pendingFlags {
			i, ok := v.index(uid)
			if ok && !v.entries[i].gone {
				item := v.entries[i]
				if err := w.WriteMessageFlagsModSeq(uint32(i+1), imap.UID(uid), imapFlags(item.flags), item.modSeq); err != nil {
					return err
				}
			}
			delete(v.pendingFlags, uid)
		}
	}
	return nil
}

type expungeOnlyWriter struct {
	write func(seqNum uint32, uid imap.UID) error
}

func (w expungeOnlyWriter) WriteRemoval(seqNum uint32, uid imap.UID) error {
	return w.write(seqNum, uid)
}
func (expungeOnlyWriter) WriteNumMessages(uint32) error { return nil }
func (expungeOnlyWriter) WriteMessageFlagsModSeq(uint32, imap.UID, []imap.Flag, uint64) error {
	return nil
}

func imapFlags(flags mailstore.Flags) []imap.Flag {
	values := flags.List()
	result := make([]imap.Flag, 0, len(values))
	for _, value := range values {
		result = append(result, imap.Flag(value))
	}
	return result
}

func storeFlagStrings(flags []imap.Flag) []string {
	values := make([]string, 0, len(flags))
	for _, flag := range flags {
		values = append(values, string(flag))
	}
	return values
}

var _ updateWriter = (*goimapserver.UpdateWriter)(nil)
