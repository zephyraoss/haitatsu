package imapserver

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	goimapserver "github.com/emersion/go-imap/v2/imapserver"

	"github.com/zephyraoss/haitatsu/internal/database/ent/message"
)

type sortRecord struct {
	index          int
	number         uint32
	arrival        time.Time
	sent           time.Time
	size           int64
	subject        string
	replyOrForward bool
	from           string
	to             string
	cc             string
}

func newSortRecord(candidate searchCandidate, kind goimapserver.NumKind) sortRecord {
	record := sortRecord{
		index:   candidate.index,
		number:  candidate.number(kind),
		arrival: candidate.arrival,
		sent:    candidate.sentDate().UTC(),
	}
	if msg := candidate.msg; msg != nil {
		record.size = msg.SizeBytes
		if msg.Subject != "" {
			subject, replyOrForward := baseSubject(msg.Subject)
			record.subject = asciiUpper(subject)
			record.replyOrForward = replyOrForward
		}
		record.from = firstMailbox(msg.FromAddresses)
		record.to = firstMailbox(msg.ToAddresses)
		record.cc = firstMailbox(msg.CcAddresses)
	}
	return record
}

func firstMailbox(addresses []string) string {
	if len(addresses) == 0 {
		return ""
	}
	address := addresses[0]
	if at := strings.LastIndexByte(address, '@'); at >= 0 {
		address = address[:at]
	}
	return asciiUpper(address)
}

func (s *session) Sort(kind goimapserver.NumKind, criteria *imap.SearchCriteria, sortCriteria []imap.SortCriterion) ([]uint32, error) {
	var fields searchFields
	for _, criterion := range sortCriteria {
		switch criterion.Key {
		case imap.SortKeyArrival:
			fields.arrival = true
		case imap.SortKeyDate:
			fields.add(message.FieldDate)
		case imap.SortKeySize:
			fields.add(message.FieldSizeBytes)
		case imap.SortKeySubject:
			fields.add(message.FieldSubject)
		case imap.SortKeyFrom:
			fields.add(message.FieldFromAddresses)
		case imap.SortKeyTo:
			fields.add(message.FieldToAddresses)
		case imap.SortKeyCc:
			fields.add(message.FieldCcAddresses)
		}
	}
	matches, err := s.matchingMessages(criteria, fields)
	if err != nil {
		return nil, err
	}
	records := make([]sortRecord, len(matches))
	for i, candidate := range matches {
		records[i] = newSortRecord(candidate, kind)
	}
	slices.SortStableFunc(records, func(a, b sortRecord) int {
		for _, criterion := range sortCriteria {
			order := compareSortKey(criterion.Key, a, b)
			if criterion.Reverse {
				order = -order
			}
			if order != 0 {
				return order
			}
		}
		return cmp.Compare(a.index, b.index)
	})
	numbers := make([]uint32, len(records))
	for i, record := range records {
		numbers[i] = record.number
	}
	return numbers, nil
}

func compareSortKey(key imap.SortKey, a, b sortRecord) int {
	switch key {
	case imap.SortKeyArrival:
		return a.arrival.Compare(b.arrival)
	case imap.SortKeyDate:
		return a.sent.Compare(b.sent)
	case imap.SortKeySize:
		return cmp.Compare(a.size, b.size)
	case imap.SortKeySubject:
		return strings.Compare(a.subject, b.subject)
	case imap.SortKeyFrom:
		return strings.Compare(a.from, b.from)
	case imap.SortKeyTo:
		return strings.Compare(a.to, b.to)
	case imap.SortKeyCc:
		return strings.Compare(a.cc, b.cc)
	}
	return 0
}
