package imapserver

import (
	"fmt"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/internal/imapwire"
)

type SessionCondStore interface {
	HighestModSeq() (uint64, error)
}

type SessionSortModSeq interface {
	SortModSeq(kind NumKind, nums []uint32) uint64
}

type SessionQResync interface {
	QResync(w *FetchWriter, options *QResyncOptions) error
}

type QResyncOptions struct {
	UIDValidity uint32
	ModSeq      uint64
	KnownUIDs   imap.UIDSet
	SeqMatch    imap.SeqSet
	UIDMatch    imap.SeqSet
}

func readModSeq(dec *imapwire.Decoder, zero bool) (uint64, error) {
	var n int64
	if !dec.ExpectSP() || !dec.ExpectNumber64(&n) {
		return 0, dec.Err()
	}
	if !zero && n == 0 {
		return 0, newClientBugError("Expected a positive mod-sequence")
	}
	return uint64(n), nil
}

func (c *Conn) highestModSeq() (uint64, error) {
	session, ok := c.session.(SessionCondStore)
	if !ok {
		return 0, newClientBugError("CONDSTORE is not supported")
	}
	return session.HighestModSeq()
}

func highestModSeqCode(n uint64) imap.ResponseCode {
	return imap.ResponseCode(fmt.Sprintf("HIGHESTMODSEQ %d", n))
}

func (c *Conn) writeHighestModSeq(n uint64) error {
	resp := &imap.StatusResponse{Type: imap.StatusResponseTypeOK, Code: "NOMODSEQ", Text: "No permanent mod-sequences"}
	if n != 0 {
		resp.Code, resp.Text = highestModSeqCode(n), "Highest mod-sequence"
	}
	return c.writeStatusResp("", resp)
}

func (c *Conn) enableCondStore() error {
	if !c.server.options.caps().Has(imap.CapCondStore) {
		return newClientBugError("CONDSTORE is not supported")
	}
	if c.enabled.Has(imap.CapCondStore) {
		return nil
	}
	if c.state == imap.ConnStateSelected {
		n, err := c.highestModSeq()
		if err != nil {
			return err
		}
		if err := c.writeHighestModSeq(n); err != nil {
			return err
		}
	}
	c.mutex.Lock()
	c.enabled[imap.CapCondStore] = struct{}{}
	c.mutex.Unlock()
	return nil
}

func (c *Conn) readSelectParams(dec *imapwire.Decoder, options *imap.SelectOptions) (*QResyncOptions, error) {
	var q *QResyncOptions
	err := dec.ExpectList(func() error {
		var name string
		if !dec.ExpectAtom(&name) {
			return dec.Err()
		}
		switch strings.ToUpper(name) {
		case "CONDSTORE":
			if options.CondStore || !c.server.options.caps().Has(imap.CapCondStore) {
				return newClientBugError("Invalid CONDSTORE parameter")
			}
			options.CondStore = true
		case "QRESYNC":
			if q != nil || !c.enabled.Has(imap.CapQResync) {
				return newClientBugError("Invalid or disabled QRESYNC parameter")
			}
			q = &QResyncOptions{}
			return readQResync(dec, q)
		default:
			return newClientBugError("Unknown SELECT parameter")
		}
		return nil
	})
	if err == nil && !options.CondStore && q == nil {
		return nil, newClientBugError("Missing SELECT parameter")
	}
	return q, err
}

func readQResync(dec *imapwire.Decoder, q *QResyncOptions) error {
	if !dec.ExpectSP() || !dec.ExpectSpecial('(') || !dec.ExpectNumber(&q.UIDValidity) {
		return dec.Err()
	}
	if q.UIDValidity == 0 {
		return newClientBugError("Invalid UIDVALIDITY")
	}
	var err error
	if q.ModSeq, err = readModSeq(dec, false); err != nil {
		return err
	}
	more := dec.SP()
	if more && !dec.Special('(') {
		if !dec.ExpectUIDSet(&q.KnownUIDs) || q.KnownUIDs.Dynamic() {
			return newClientBugError("Invalid known UID set")
		}
		more = dec.SP()
		if more && !dec.ExpectSpecial('(') {
			return dec.Err()
		}
	}
	if more {
		n, err := readMatchSet(dec, &q.SeqMatch)
		if err != nil {
			return err
		}
		if !dec.ExpectSP() {
			return dec.Err()
		}
		m, err := readMatchSet(dec, &q.UIDMatch)
		if err != nil {
			return err
		}
		if n != m {
			return newClientBugError("Sequence match sets have different lengths")
		}
		if !dec.ExpectSpecial(')') {
			return dec.Err()
		}
	}
	if !dec.ExpectSpecial(')') {
		return dec.Err()
	}
	return nil
}

func readMatchSet(dec *imapwire.Decoder, set *imap.SeqSet) (uint64, error) {
	var count uint64
	var prev uint32
	for {
		var start uint32
		if !dec.ExpectNumber(&start) {
			return 0, dec.Err()
		}
		end := start
		if dec.Special(':') && !dec.ExpectNumber(&end) {
			return 0, dec.Err()
		}
		if start <= prev || end < start {
			return 0, newClientBugError("Expected ascending sequence match data")
		}
		*set = append(*set, imap.SeqRange{Start: start, Stop: end})
		count += uint64(end-start) + 1
		prev = end
		if !dec.Special(',') {
			return count, nil
		}
	}
}

func (c *Conn) writeVanished(uids imap.UIDSet, earlier bool) error {
	if len(uids) == 0 {
		return nil
	}
	enc := newResponseEncoder(c)
	defer enc.end()
	enc.Atom("*").SP().Atom("VANISHED").SP()
	if earlier {
		enc.Atom("(EARLIER)").SP()
	}
	return enc.NumSet(uids).CRLF()
}

func (c *Conn) writeRemoval(seq uint32, uid imap.UID) error {
	if c.enabled.Has(imap.CapQResync) {
		return c.writeVanished(imap.UIDSetNum(uid), false)
	}
	return c.writeExpunge(seq)
}

func (w *UpdateWriter) WriteHighestModSeq(n uint64) error {
	if !w.conn.enabled.Has(imap.CapCondStore) {
		return nil
	}
	if n == 0 {
		return nil
	}
	return w.conn.writeHighestModSeq(n)
}

func (w *UpdateWriter) WriteRemoval(seq uint32, uid imap.UID) error {
	if !w.allowExpunge {
		return fmt.Errorf("imapserver: removal is not allowed in this context")
	}
	return w.conn.writeRemoval(seq, uid)
}

func (w *ExpungeWriter) WriteRemoval(seq uint32, uid imap.UID) error {
	if w.conn == nil {
		return nil
	}
	w.expunged = true
	return w.conn.writeRemoval(seq, uid)
}

func (w *MoveWriter) WriteRemoval(seq uint32, uid imap.UID) error {
	return w.conn.writeRemoval(seq, uid)
}

func (w *FetchWriter) Updates() *UpdateWriter {
	return &UpdateWriter{conn: w.conn}
}

func (w *FetchWriter) WriteVanishedEarlier(uids imap.UIDSet) error {
	return w.conn.writeVanished(uids, true)
}

func (w *FetchResponseWriter) WriteModSeq(n uint64) {
	w.writeItemSep()
	w.enc.Atom("MODSEQ").SP().Special('(').ModSeq(n).Special(')')
}
