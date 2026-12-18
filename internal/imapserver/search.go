package imapserver

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	goimapserver "github.com/emersion/go-imap/v2/imapserver"

	"github.com/zephyraoss/haitatsu/internal/database/ent"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailboxmessage"
	"github.com/zephyraoss/haitatsu/internal/database/ent/message"
)

type searchCandidate struct {
	index   int
	entry   *entry
	arrival time.Time
	msg     *ent.Message
	raw     []byte
}

type searchContext struct {
	ctx       context.Context
	session   *session
	blobBytes int64
}

const (
	searchBatchSize    = 500
	searchMaxMessages  = 100_000
	searchMaxBlobBytes = int64(256) << 20
)

var errSearchTooLarge = &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeLimit, Text: "Search exceeds server limits; narrow the criteria"}

func (s *session) Search(kind goimapserver.NumKind, criteria *imap.SearchCriteria, options *imap.SearchOptions) (*imap.SearchData, error) {
	matches, err := s.matchingMessages(criteria, searchFields{})
	if err != nil {
		return nil, err
	}
	var seqSet imap.SeqSet
	var uidSet imap.UIDSet
	var minNum, maxNum uint32
	var highest uint64
	includeModSeq := criteria.HasModSeq()
	for _, candidate := range matches {
		num := candidate.number(kind)
		if includeModSeq {
			highest = max(highest, candidate.entry.modSeq)
		}
		if kind == goimapserver.NumKindUID {
			uidSet.AddNum(imap.UID(num))
		} else {
			seqSet.AddNum(num)
		}
		if minNum == 0 || num < minNum {
			minNum = num
		}
		if num > maxNum {
			maxNum = num
		}
	}
	if includeModSeq && len(matches) > 0 && options != nil && !options.ReturnAll && !options.ReturnCount {
		highest = 0
		if options.ReturnMin {
			highest = matches[0].entry.modSeq
		}
		if options.ReturnMax {
			highest = max(highest, matches[len(matches)-1].entry.modSeq)
		}
	}
	data := &imap.SearchData{Count: uint32(len(matches)), Min: minNum, Max: maxNum, ModSeq: highest}
	if kind == goimapserver.NumKindUID {
		data.All = uidSet
	} else {
		data.All = seqSet
	}
	return data, nil
}

func (s *session) matchingMessages(criteria *imap.SearchCriteria, result searchFields) ([]searchCandidate, error) {
	if s.view == nil {
		return nil, errNotSelected
	}
	ctx := context.Background()
	if err := s.resync(ctx, nil, syncMode{}); err != nil {
		return nil, err
	}
	candidates := make([]searchCandidate, 0, min(len(s.view.entries), searchMaxMessages))
	for i := range s.view.entries {
		item := &s.view.entries[i]
		if item.gone {
			continue
		}
		if len(candidates) == searchMaxMessages {
			return nil, errSearchTooLarge
		}
		candidates = append(candidates, searchCandidate{index: i, entry: item})
	}

	sc := &searchContext{ctx: ctx, session: s}
	var fields searchFields
	fields.addCriteria(criteria)
	viewOnly := fields.empty()
	if viewOnly {
		matches, err := sc.filter(criteria, candidates)
		if err != nil || result.empty() {
			return matches, err
		}
		candidates = matches
		fields = result
	} else {
		fields.arrival = fields.arrival || result.arrival
		fields.add(result.message...)
	}

	matches := candidates[:0]
	for batch := range slices.Chunk(candidates, searchBatchSize) {
		rows, err := s.searchCandidates(ctx, batch, fields)
		if err != nil {
			return nil, err
		}
		if !viewOnly {
			rows, err = sc.filter(criteria, rows)
			if err != nil {
				return nil, err
			}
		}
		matches = append(matches, rows...)
	}
	return matches, nil
}

func (sc *searchContext) filter(criteria *imap.SearchCriteria, candidates []searchCandidate) ([]searchCandidate, error) {
	matches := candidates[:0]
	for _, candidate := range candidates {
		matched, err := sc.matches(criteria, &candidate)
		if err != nil {
			return nil, err
		}
		if matched {
			candidate.raw = nil
			matches = append(matches, candidate)
		}
	}
	clear(candidates[len(matches):])
	return matches, nil
}

func (c searchCandidate) number(kind goimapserver.NumKind) uint32 {
	if kind == goimapserver.NumKindUID {
		return c.entry.uid
	}
	return uint32(c.index + 1)
}

func (c searchCandidate) sentDate() time.Time {
	if c.msg != nil && c.msg.Date != nil {
		return *c.msg.Date
	}
	return c.arrival
}

type searchFields struct {
	arrival bool
	message []string
}

func (f searchFields) empty() bool {
	return !f.arrival && len(f.message) == 0
}

func (f *searchFields) add(fields ...string) {
	for _, field := range fields {
		if !slices.Contains(f.message, field) {
			f.message = append(f.message, field)
		}
	}
}

func (f *searchFields) addCriteria(criteria *imap.SearchCriteria) {
	if criteria == nil {
		return
	}
	if !criteria.Since.IsZero() || !criteria.Before.IsZero() {
		f.arrival = true
	}
	if !criteria.SentSince.IsZero() || !criteria.SentBefore.IsZero() {
		f.add(message.FieldDate)
	}
	if criteria.Larger > 0 || criteria.Smaller > 0 {
		f.add(message.FieldSizeBytes)
	}
	if len(criteria.Body) > 0 || len(criteria.Text) > 0 {
		f.add(message.FieldBlobKey, message.FieldSizeBytes)
	}
	for _, field := range criteria.Header {
		switch strings.ToLower(field.Key) {
		case "from":
			f.add(message.FieldFromAddresses)
		case "to":
			f.add(message.FieldToAddresses)
		case "cc":
			f.add(message.FieldCcAddresses)
		case "bcc":
			f.add(message.FieldBccAddresses)
		case "subject":
			f.add(message.FieldSubject)
		default:
			f.add(message.FieldHeaders)
		}
	}
	for i := range criteria.Not {
		f.addCriteria(&criteria.Not[i])
	}
	for i := range criteria.Or {
		f.addCriteria(&criteria.Or[i][0])
		f.addCriteria(&criteria.Or[i][1])
	}
}

func (s *session) searchCandidates(ctx context.Context, batch []searchCandidate, fields searchFields) ([]searchCandidate, error) {
	ids := make([]string, 0, len(batch))
	if len(fields.message) > 0 {
		for _, candidate := range batch {
			ids = append(ids, candidate.entry.messageID)
		}
		rows, err := s.client.Message.Query().Where(message.IDIn(ids...)).Select(fields.message...).All(ctx)
		if err != nil {
			return nil, err
		}
		msgs := make(map[string]*ent.Message, len(rows))
		for _, msg := range rows {
			msgs[msg.ID] = msg
		}
		found := batch[:0]
		for _, candidate := range batch {
			if msg := msgs[candidate.entry.messageID]; msg != nil {
				candidate.msg = msg
				found = append(found, candidate)
			}
		}
		batch = found
	}
	fallback := slices.Contains(fields.message, message.FieldDate)
	if !fields.arrival && !fallback {
		return batch, nil
	}
	ids = ids[:0]
	for _, candidate := range batch {
		if fields.arrival || candidate.msg.Date == nil {
			ids = append(ids, candidate.entry.itemID)
		}
	}
	if len(ids) == 0 {
		return batch, nil
	}
	rows, err := s.client.MailboxMessage.Query().Where(mailboxmessage.IDIn(ids...)).
		Select(mailboxmessage.FieldID, mailboxmessage.FieldCreatedAt).All(ctx)
	if err != nil {
		return nil, err
	}
	arrivals := make(map[string]time.Time, len(rows))
	for _, item := range rows {
		arrivals[item.ID] = item.CreatedAt
	}
	result := batch[:0]
	for _, candidate := range batch {
		if fields.arrival || candidate.msg.Date == nil {
			var ok bool
			candidate.arrival, ok = arrivals[candidate.entry.itemID]
			if !ok {
				continue
			}
		}
		result = append(result, candidate)
	}
	return result, nil
}

func (sc *searchContext) raw(candidate *searchCandidate) ([]byte, error) {
	if candidate.raw != nil {
		return candidate.raw, nil
	}
	if sc.blobBytes+candidate.msg.SizeBytes > searchMaxBlobBytes {
		return nil, errSearchTooLarge
	}
	raw, err := sc.session.blobs.GetMessage(sc.ctx, candidate.msg.BlobKey)
	if err != nil {
		return nil, err
	}
	sc.blobBytes += int64(len(raw))
	if sc.blobBytes > searchMaxBlobBytes {
		return nil, errSearchTooLarge
	}
	candidate.raw = raw
	return raw, nil
}

func (sc *searchContext) matches(criteria *imap.SearchCriteria, candidate *searchCandidate) (bool, error) {
	if criteria == nil {
		return true, nil
	}
	if criteria.ModSeq != nil && candidate.entry.modSeq < criteria.ModSeq.ModSeq {
		return false, nil
	}
	seq := uint32(candidate.index + 1)
	for _, set := range criteria.SeqNum {
		if !(&set).Contains(seq) && !(set.Dynamic() && candidate.index == len(sc.session.view.entries)-1) {
			return false, nil
		}
	}
	for _, set := range criteria.UID {
		if !set.Contains(imap.UID(candidate.entry.uid)) && !(set.Dynamic() && candidate.index == len(sc.session.view.entries)-1) {
			return false, nil
		}
	}
	if !criteria.Since.IsZero() && dateOnly(candidate.arrival).Before(dateOnly(criteria.Since)) {
		return false, nil
	}
	if !criteria.Before.IsZero() && !dateOnly(candidate.arrival).Before(dateOnly(criteria.Before)) {
		return false, nil
	}
	if !criteria.SentSince.IsZero() && dateOnly(candidate.sentDate()).Before(dateOnly(criteria.SentSince)) {
		return false, nil
	}
	if !criteria.SentBefore.IsZero() && !dateOnly(candidate.sentDate()).Before(dateOnly(criteria.SentBefore)) {
		return false, nil
	}
	for _, flag := range criteria.Flag {
		if !candidate.entry.flags.Has(string(flag)) {
			return false, nil
		}
	}
	for _, flag := range criteria.NotFlag {
		if candidate.entry.flags.Has(string(flag)) {
			return false, nil
		}
	}
	if criteria.Larger > 0 && candidate.msg.SizeBytes <= criteria.Larger {
		return false, nil
	}
	if criteria.Smaller > 0 && candidate.msg.SizeBytes >= criteria.Smaller {
		return false, nil
	}
	for _, field := range criteria.Header {
		if !headerMatches(candidate.msg, field) {
			return false, nil
		}
	}
	if len(criteria.Body) > 0 || len(criteria.Text) > 0 {
		raw, err := sc.raw(candidate)
		if err != nil {
			return false, err
		}
		body := bodyText(raw)
		for _, term := range criteria.Body {
			if !containsFold(body, term) {
				return false, nil
			}
		}
		for _, term := range criteria.Text {
			if !containsFold(string(raw), term) {
				return false, nil
			}
		}
	}
	for _, not := range criteria.Not {
		matched, err := sc.matches(&not, candidate)
		if err != nil {
			return false, err
		}
		if matched {
			return false, nil
		}
	}
	for _, or := range criteria.Or {
		left, err := sc.matches(&or[0], candidate)
		if err != nil {
			return false, err
		}
		if left {
			continue
		}
		right, err := sc.matches(&or[1], candidate)
		if err != nil {
			return false, err
		}
		if !right {
			return false, nil
		}
	}
	return true, nil
}

func headerMatches(msg *ent.Message, field imap.SearchCriteriaHeaderField) bool {
	key := strings.ToLower(field.Key)
	switch key {
	case "from":
		return anyContains(msg.FromAddresses, field.Value)
	case "to":
		return anyContains(msg.ToAddresses, field.Value)
	case "cc":
		return anyContains(msg.CcAddresses, field.Value)
	case "bcc":
		return anyContains(msg.BccAddresses, field.Value)
	case "subject":
		return containsFold(msg.Subject, field.Value)
	}
	for name, values := range msg.Headers {
		if strings.ToLower(name) != key {
			continue
		}
		if field.Value == "" {
			return true
		}
		if anyContains(values, field.Value) {
			return true
		}
	}
	return false
}

func anyContains(values []string, needle string) bool {
	if needle == "" {
		return len(values) > 0
	}
	for _, value := range values {
		if containsFold(value, needle) {
			return true
		}
	}
	return false
}

func bodyText(raw []byte) string {
	_, body, ok := strings.Cut(string(raw), "\r\n\r\n")
	if !ok {
		_, body, _ = strings.Cut(string(raw), "\n\n")
	}
	return body
}
