package imapserver

import (
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/internal/imapwire"
)

func (c *Conn) handleExpunge(dec *imapwire.Decoder, code *imap.ResponseCode) error {
	if !dec.ExpectCRLF() {
		return dec.Err()
	}
	return c.expunge(nil, code)
}

func (c *Conn) handleUIDExpunge(dec *imapwire.Decoder, code *imap.ResponseCode) error {
	var uidSet imap.UIDSet
	if !dec.ExpectSP() || !dec.ExpectUIDSet(&uidSet) || !dec.ExpectCRLF() {
		return dec.Err()
	}
	return c.expunge(&uidSet, code)
}

func (c *Conn) expunge(uids *imap.UIDSet, code *imap.ResponseCode) error {
	if err := c.checkState(imap.ConnStateSelected); err != nil {
		return err
	}
	w := &ExpungeWriter{conn: c}
	if err := c.session.Expunge(w, uids); err != nil {
		return err
	}
	if w.expunged && c.enabled.Has(imap.CapQResync) {
		n, err := c.highestModSeq()
		if err != nil {
			return err
		}
		if n != 0 {
			*code = highestModSeqCode(n)
		}
	}
	return nil
}

func (c *Conn) writeExpunge(seqNum uint32) error {
	enc := newResponseEncoder(c)
	defer enc.end()
	enc.Atom("*").SP().Number(seqNum).SP().Atom("EXPUNGE")
	return enc.CRLF()
}

// ExpungeWriter writes EXPUNGE updates.
type ExpungeWriter struct {
	expunged bool
	conn     *Conn
}

// WriteExpunge notifies the client that the message with the provided sequence
// number has been deleted.
func (w *ExpungeWriter) WriteExpunge(seqNum uint32) error {
	if w.conn == nil {
		return nil
	}
	return w.conn.writeExpunge(seqNum)
}
