package imapserver

import (
	"context"
	"slices"

	"github.com/emersion/go-imap/v2"
	goimapserver "github.com/emersion/go-imap/v2/imapserver"

	"github.com/zephyraoss/haitatsu/internal/database/ent/mailboxmessage"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailboxmessagelabel"
)

func (s *session) HighestModSeq() (uint64, error) {
	c, err := s.currentContainer(context.Background())
	if err != nil {
		return 0, err
	}
	return c.highest(), nil
}

func (s *session) SortModSeq(kind goimapserver.NumKind, nums []uint32) uint64 {
	var highest uint64
	for _, n := range nums {
		i := int(n - 1)
		if kind == goimapserver.NumKindUID {
			i, _ = s.view.index(n)
		}
		highest = max(highest, s.view.entries[i].modSeq)
	}
	return highest
}

func (s *session) QResync(w *goimapserver.FetchWriter, q *goimapserver.QResyncOptions) error {
	uids := q.KnownUIDs
	if len(uids) == 0 {
		uids = imap.UIDSet{{Start: 1, Stop: 0}}
	}
	matched := s.view.matchedUID(q.SeqMatch, q.UIDMatch)
	return s.fetch(w, uids, &imap.FetchOptions{Flags: true, UID: true, ModSeq: true, ChangedSince: q.ModSeq, Vanished: true}, matched)
}

func (v *view) matchedUID(seqs, uids imap.SeqSet) uint32 {
	var matched uint32
	var offset uint32
	for _, span := range seqs {
		for seq := span.Start; seq <= span.Stop && seq <= uint32(len(v.entries)); seq++ {
			uid := uids[0].Start + offset
			if v.entries[seq-1].uid != uid {
				return matched
			}
			matched = uid
			if uid == uids[0].Stop {
				uids = uids[1:]
				offset = 0
			} else {
				offset++
			}
		}
	}
	return matched
}

func (s *session) changedIndexes(ctx context.Context, set imap.NumSet, since uint64) ([]int, error) {
	v := s.view
	var rows []struct {
		UID uint32 `json:"uid"`
	}
	var err error
	if v.container.isLabel() {
		err = s.client.MailboxMessageLabel.Query().
			Where(mailboxmessagelabel.LabelIDEQ(v.container.label.ID), mailboxmessagelabel.ModSeqGT(int64(since))).
			Select(mailboxmessagelabel.FieldUID).Scan(ctx, &rows)
	} else {
		err = s.client.MailboxMessage.Query().
			Where(mailboxmessage.FolderIDEQ(v.container.folder.ID), mailboxmessage.ModSeqGT(int64(since)), mailboxmessage.DeletedAtIsNil()).
			Select(mailboxmessage.FieldUID).Scan(ctx, &rows)
	}
	if err != nil {
		return nil, err
	}
	indexes := make([]int, 0, len(rows))
	for _, row := range rows {
		i, ok := v.index(row.UID)
		if !ok || v.entries[i].gone || v.entries[i].modSeq <= since {
			continue
		}
		last := i == len(v.entries)-1
		switch nums := set.(type) {
		case imap.UIDSet:
			if !nums.Contains(imap.UID(row.UID)) && !(nums.Dynamic() && last) {
				continue
			}
		case imap.SeqSet:
			if !nums.Contains(uint32(i+1)) && !(nums.Dynamic() && last) {
				continue
			}
		}
		indexes = append(indexes, i)
	}
	slices.Sort(indexes)
	return indexes, nil
}

func (s *session) vanished(ctx context.Context, known imap.UIDSet, since uint64, matched uint32) (imap.UIDSet, error) {
	v := s.view
	rows, complete, err := s.expungedSince(ctx, since)
	if err != nil {
		return nil, err
	}
	var gone imap.UIDSet
	if complete {
		for _, row := range rows {
			if row.UID > matched && known.Contains(imap.UID(row.UID)) {
				gone.AddNum(imap.UID(row.UID))
			}
		}
		return gone, nil
	}
	for _, span := range known {
		start, end := uint32(span.Start), uint32(span.Stop)
		if start == 0 {
			continue
		}
		if end == 0 {
			end = v.container.uidNext - 1
		}
		start = max(start, matched+1)
		end = min(end, v.container.uidNext-1)
		if start > end {
			continue
		}
		i, _ := v.index(start)
		for ; i < len(v.entries) && v.entries[i].uid <= end; i++ {
			if v.entries[i].gone {
				continue
			}
			uid := v.entries[i].uid
			if uid > start {
				gone.AddRange(imap.UID(start), imap.UID(uid-1))
			}
			start = uid + 1
		}
		if start <= end {
			gone.AddRange(imap.UID(start), imap.UID(end))
		}
	}
	return gone, nil
}
