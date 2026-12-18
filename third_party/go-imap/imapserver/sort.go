package imapserver

import (
	"fmt"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/internal/imapwire"
)

type SessionSort interface {
	Sort(kind NumKind, criteria *imap.SearchCriteria, sortCriteria []imap.SortCriterion) ([]uint32, error)
}

type SessionThread interface {
	Thread(kind NumKind, algorithm imap.ThreadAlgorithm, criteria *imap.SearchCriteria) ([]imap.ThreadData, error)
}

func (c *Conn) handleSort(dec *imapwire.Decoder, numKind NumKind) error {
	if !dec.ExpectSP() {
		return dec.Err()
	}
	sortCriteria, err := readSortCriteria(dec)
	if err != nil {
		return fmt.Errorf("in sort-criteria: %w", err)
	}
	if !dec.ExpectSP() {
		return dec.Err()
	}
	criteria, err := readCharsetSearchCriteria(dec)
	if err != nil {
		return err
	}
	if err := c.checkState(imap.ConnStateSelected); err != nil {
		return err
	}
	if criteria.HasModSeq() {
		if err := c.enableCondStore(); err != nil {
			return err
		}
	}
	session, ok := c.session.(SessionSort)
	if !ok {
		return newClientBugError("SORT is not supported")
	}
	nums, err := session.Sort(numKind, criteria, sortCriteria)
	if err != nil {
		return err
	}
	enc := newResponseEncoder(c)
	defer enc.end()
	enc.Atom("*").SP().Atom("SORT")
	for _, num := range nums {
		enc.SP().Number(num)
	}
	if len(nums) > 0 && criteria.HasModSeq() {
		if session, ok := c.session.(SessionSortModSeq); ok {
			enc.SP().Special('(').Atom("MODSEQ").SP().ModSeq(session.SortModSeq(numKind, nums)).Special(')')
		}
	}
	return enc.CRLF()
}

func (c *Conn) handleThread(dec *imapwire.Decoder, numKind NumKind) error {
	var algorithm string
	if !dec.ExpectSP() || !dec.ExpectAtom(&algorithm) || !dec.ExpectSP() {
		return dec.Err()
	}
	criteria, err := readCharsetSearchCriteria(dec)
	if err != nil {
		return err
	}
	if err := c.checkState(imap.ConnStateSelected); err != nil {
		return err
	}
	if criteria.HasModSeq() {
		if err := c.enableCondStore(); err != nil {
			return err
		}
	}
	session, ok := c.session.(SessionThread)
	if !ok {
		return newClientBugError("THREAD is not supported")
	}
	threads, err := session.Thread(numKind, imap.ThreadAlgorithm(strings.ToUpper(algorithm)), criteria)
	if err != nil {
		return err
	}
	enc := newResponseEncoder(c)
	defer enc.end()
	enc.Atom("*").SP().Atom("THREAD")
	if len(threads) > 0 {
		enc.SP()
	}
	for _, thread := range threads {
		writeThread(enc.Encoder, thread)
	}
	return enc.CRLF()
}

func writeThread(enc *imapwire.Encoder, thread imap.ThreadData) {
	enc.Special('(')
	for i, num := range thread.Chain {
		if i > 0 {
			enc.SP()
		}
		enc.Number(num)
	}
	if len(thread.Chain) > 0 && len(thread.SubThreads) > 0 {
		enc.SP()
	}
	for _, sub := range thread.SubThreads {
		writeThread(enc, sub)
	}
	enc.Special(')')
}

func readSortCriteria(dec *imapwire.Decoder) ([]imap.SortCriterion, error) {
	var criteria []imap.SortCriterion
	reverse := false
	err := dec.ExpectList(func() error {
		var atom string
		if !dec.ExpectAtom(&atom) {
			return dec.Err()
		}
		atom = strings.ToUpper(atom)
		if atom == "REVERSE" {
			if reverse {
				return newClientBugError("REVERSE must be followed by a sort key")
			}
			reverse = true
			return nil
		}
		switch key := imap.SortKey(atom); key {
		case imap.SortKeyArrival, imap.SortKeyCc, imap.SortKeyDate, imap.SortKeyFrom, imap.SortKeySize, imap.SortKeySubject, imap.SortKeyTo:
			criteria = append(criteria, imap.SortCriterion{Key: key, Reverse: reverse})
			reverse = false
			return nil
		default:
			return newClientBugError("Unknown sort key: " + atom)
		}
	})
	if err != nil {
		return nil, err
	}
	if reverse || len(criteria) == 0 {
		return nil, newClientBugError("Invalid sort criteria")
	}
	return criteria, nil
}

func readCharsetSearchCriteria(dec *imapwire.Decoder) (*imap.SearchCriteria, error) {
	var charset string
	if !dec.ExpectAString(&charset) || !dec.ExpectSP() {
		return nil, dec.Err()
	}
	switch strings.ToUpper(charset) {
	case "US-ASCII", "UTF-8":
	default:
		return nil, &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeBadCharset,
			Text: "Only US-ASCII and UTF-8 are supported charsets",
		}
	}
	var criteria imap.SearchCriteria
	for {
		if err := readSearchKey(&criteria, dec); err != nil {
			return nil, fmt.Errorf("in search-key: %w", err)
		}
		if !dec.SP() {
			break
		}
	}
	if !dec.ExpectCRLF() {
		return nil, dec.Err()
	}
	return &criteria, nil
}
