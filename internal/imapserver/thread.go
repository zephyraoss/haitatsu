package imapserver

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strconv"

	"github.com/emersion/go-imap/v2"
	goimapserver "github.com/emersion/go-imap/v2/imapserver"

	"github.com/zephyraoss/haitatsu/internal/database/ent/message"
	"github.com/zephyraoss/haitatsu/internal/mailparse"
)

type threadNode struct {
	record   *sortRecord
	parent   *threadNode
	children []*threadNode
}

func (n *threadNode) dummy() bool { return n.record == nil }

func (n *threadNode) sortKey() *sortRecord {
	if n.record != nil || len(n.children) == 0 {
		return n.record
	}
	return n.children[0].sortKey()
}

func (s *session) Thread(kind goimapserver.NumKind, algorithm imap.ThreadAlgorithm, criteria *imap.SearchCriteria) ([]imap.ThreadData, error) {
	if algorithm != imap.ThreadOrderedSubject && algorithm != imap.ThreadReferences {
		return nil, &imap.Error{Type: imap.StatusResponseTypeBad, Text: "Unsupported threading algorithm"}
	}
	fields := searchFields{message: []string{message.FieldDate, message.FieldSubject}}
	if algorithm == imap.ThreadReferences {
		fields.add(message.FieldRfcMessageID, message.FieldReferenceIds)
	}
	matches, err := s.matchingMessages(criteria, fields)
	if err != nil {
		return nil, err
	}
	records := make([]sortRecord, len(matches))
	for i, candidate := range matches {
		records[i] = newSortRecord(candidate, kind)
	}
	var roots []*threadNode
	if algorithm == imap.ThreadOrderedSubject {
		roots = orderedSubjectThreads(records)
	} else {
		references, err := s.threadReferences(context.Background(), matches)
		if err != nil {
			return nil, err
		}
		roots = referenceThreads(records, references)
	}
	threads := make([]imap.ThreadData, len(roots))
	for i, root := range roots {
		threads[i] = threadData(root)
	}
	return threads, nil
}

type messageReferences struct {
	messageID  string
	references []string
}

func (s *session) threadReferences(ctx context.Context, matches []searchCandidate) ([]messageReferences, error) {
	result := make([]messageReferences, len(matches))
	missing := map[string][]int{}
	for i, candidate := range matches {
		result[i] = messageReferences{messageID: candidate.msg.RfcMessageID, references: candidate.msg.ReferenceIds}
		if candidate.msg.ReferenceIds == nil {
			missing[candidate.msg.ID] = append(missing[candidate.msg.ID], i)
		}
	}
	ids := make([]string, 0, len(missing))
	for id := range missing {
		ids = append(ids, id)
	}
	for start := 0; start < len(ids); start += searchBatchSize {
		rows, err := s.client.Message.Query().
			Where(message.IDIn(ids[start:min(start+searchBatchSize, len(ids))]...)).
			Select(message.FieldID, message.FieldHeaders).
			All(ctx)
		if err != nil {
			return nil, err
		}
		backfill := make(map[string][]string, len(rows))
		for _, row := range rows {
			references := mailparse.ReferenceIDsFromHeaders(row.Headers)
			backfill[row.ID] = references
			for _, i := range missing[row.ID] {
				result[i].references = references
			}
		}
		if err := s.saveReferenceIDs(ctx, backfill); err != nil {
			slog.Warn("store imap thread references failed", "error", err)
		}
	}
	return result, nil
}

func (s *session) saveReferenceIDs(ctx context.Context, references map[string][]string) error {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return err
	}
	for id, ids := range references {
		if err := tx.Message.UpdateOneID(id).SetReferenceIds(ids).Exec(ctx); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func orderedSubjectThreads(records []sortRecord) []*threadNode {
	sorted := slices.Clone(records)
	slices.SortStableFunc(sorted, func(a, b sortRecord) int {
		if order := cmp.Compare(a.subject, b.subject); order != 0 {
			return order
		}
		return compareSent(&a, &b)
	})
	var roots []*threadNode
	for i := range sorted {
		record := &sorted[i]
		node := &threadNode{record: record}
		if len(roots) > 0 && roots[len(roots)-1].record.subject == record.subject {
			adopt(roots[len(roots)-1], node)
			continue
		}
		roots = append(roots, node)
	}
	sortSiblings(roots)
	return roots
}

func referenceThreads(records []sortRecord, references []messageReferences) []*threadNode {
	table := map[string]*threadNode{}
	containerFor := func(id string) *threadNode {
		node, ok := table[id]
		if !ok {
			node = &threadNode{}
			table[id] = node
		}
		return node
	}
	all := make([]*threadNode, 0, len(records))
	for i := range records {
		id := references[i].messageID
		node, exists := table[id]
		if id == "" || (exists && !node.dummy()) {
			node = &threadNode{}
			table["\x00"+strconv.Itoa(i)] = node
		} else if !exists {
			node = containerFor(id)
		}
		node.record = &records[i]
		all = append(all, node)

		refs := references[i].references
		for j := 0; j+1 < len(refs); j++ {
			parent, child := containerFor(refs[j]), containerFor(refs[j+1])
			if child.parent == nil && !createsLoop(parent, child) {
				adopt(parent, child)
			}
		}
		if node.parent != nil {
			detach(node)
		}
		if len(refs) > 0 {
			if parent := containerFor(refs[len(refs)-1]); !createsLoop(parent, node) {
				adopt(parent, node)
			}
		}
	}
	roots := pruneDummies(rootsInMailboxOrder(all), true)
	roots = groupBySubject(roots)
	sortSiblings(roots)
	return roots
}

func rootsInMailboxOrder(nodes []*threadNode) []*threadNode {
	seen := map[*threadNode]bool{}
	var roots []*threadNode
	for _, node := range nodes {
		root := node
		for root.parent != nil {
			root = root.parent
		}
		if !seen[root] {
			seen[root] = true
			roots = append(roots, root)
		}
	}
	return roots
}

func adopt(parent, child *threadNode) {
	child.parent = parent
	parent.children = append(parent.children, child)
}

func detach(node *threadNode) {
	parent := node.parent
	parent.children = slices.DeleteFunc(parent.children, func(n *threadNode) bool { return n == node })
	node.parent = nil
}

func createsLoop(parent, child *threadNode) bool {
	for n := parent; n != nil; n = n.parent {
		if n == child {
			return true
		}
	}
	return false
}

func pruneDummies(nodes []*threadNode, atRoot bool) []*threadNode {
	var kept []*threadNode
	for _, node := range nodes {
		node.children = pruneDummies(node.children, false)
		if !node.dummy() {
			kept = append(kept, node)
			continue
		}
		switch {
		case len(node.children) == 0:
		case atRoot && len(node.children) > 1:
			kept = append(kept, node)
		default:
			for _, child := range node.children {
				child.parent = node.parent
			}
			kept = append(kept, node.children...)
		}
	}
	return kept
}

func threadSubject(node *threadNode) *sortRecord {
	if node.record != nil {
		return node.record
	}
	if len(node.children) > 0 {
		return node.children[0].record
	}
	return nil
}

func groupBySubject(roots []*threadNode) []*threadNode {
	subjects := map[string]*threadNode{}
	for _, node := range roots {
		record := threadSubject(node)
		if record == nil || record.subject == "" {
			continue
		}
		current, ok := subjects[record.subject]
		if !ok {
			subjects[record.subject] = node
			continue
		}
		if !current.dummy() && (node.dummy() || (current.record.replyOrForward && !node.record.replyOrForward)) {
			subjects[record.subject] = node
		}
	}
	removed := map[*threadNode]bool{}
	var added []*threadNode
	for _, node := range roots {
		record := threadSubject(node)
		if removed[node] || record == nil || record.subject == "" {
			continue
		}
		existing := subjects[record.subject]
		if existing == node {
			continue
		}
		switch {
		case existing.dummy() && node.dummy():
			for _, child := range node.children {
				adopt(existing, child)
			}
			node.children = nil
		case existing.dummy():
			adopt(existing, node)
		case node.record.replyOrForward && !existing.record.replyOrForward:
			adopt(existing, node)
		default:
			merged := &threadNode{}
			adopt(merged, existing)
			adopt(merged, node)
			removed[existing] = true
			added = append(added, merged)
			subjects[record.subject] = merged
		}
		removed[node] = true
	}
	kept := slices.DeleteFunc(roots, func(n *threadNode) bool { return removed[n] })
	return append(kept, added...)
}

func sortSiblings(nodes []*threadNode) {
	for _, node := range nodes {
		sortSiblings(node.children)
	}
	slices.SortStableFunc(nodes, func(a, b *threadNode) int { return compareSent(a.sortKey(), b.sortKey()) })
}

func compareSent(a, b *sortRecord) int {
	if order := a.sent.Compare(b.sent); order != 0 {
		return order
	}
	return cmp.Compare(a.index, b.index)
}

func threadData(node *threadNode) imap.ThreadData {
	var data imap.ThreadData
	for {
		if node.record != nil {
			data.Chain = append(data.Chain, node.record.number)
		}
		if len(node.children) != 1 || node.dummy() {
			break
		}
		node = node.children[0]
	}
	for _, child := range node.children {
		data.SubThreads = append(data.SubThreads, threadData(child))
	}
	return data
}
