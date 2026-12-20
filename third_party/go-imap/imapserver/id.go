package imapserver

import (
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/internal/imapwire"
)

func (c *Conn) handleID(dec *imapwire.Decoder) error {
	if !dec.ExpectSP() {
		return dec.Err()
	}
	expectKey := true
	err := dec.ExpectNList(func() error {
		var value string
		if expectKey {
			if !dec.ExpectString(&value) {
				return dec.Err()
			}
		} else if !dec.ExpectNString(&value) {
			return dec.Err()
		}
		expectKey = !expectKey
		return nil
	})
	if err != nil {
		return err
	}
	if !expectKey {
		return newClientBugError("ID field is missing a value")
	}
	if !dec.ExpectCRLF() {
		return dec.Err()
	}
	return c.writeID(c.server.options.ID)
}

func (c *Conn) writeID(data *imap.IDData) error {
	enc := newResponseEncoder(c)
	defer enc.end()
	enc.Atom("*").SP().Atom("ID").SP()
	fields := idFields(data)
	if len(fields) == 0 {
		enc.NIL()
		return enc.CRLF()
	}
	enc.List(len(fields), func(i int) {
		enc.String(fields[i][0]).SP().String(fields[i][1])
	})
	return enc.CRLF()
}

func idFields(data *imap.IDData) [][2]string {
	if data == nil {
		return nil
	}
	all := [][2]string{
		{"name", data.Name},
		{"version", data.Version},
		{"os", data.OS},
		{"os-version", data.OSVersion},
		{"vendor", data.Vendor},
		{"support-url", data.SupportURL},
		{"address", data.Address},
		{"date", data.Date},
		{"command", data.Command},
		{"arguments", data.Arguments},
		{"environment", data.Environment},
	}
	fields := all[:0]
	for _, field := range all {
		if field[1] != "" {
			fields = append(fields, field)
		}
	}
	return fields
}
