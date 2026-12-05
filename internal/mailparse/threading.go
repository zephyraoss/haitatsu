package mailparse

import (
	"bufio"
	"bytes"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"
)

func HeaderBlock(raw []byte) []byte {
	source := bytes.NewReader(raw)
	buffered := bufio.NewReader(source)
	if _, err := textproto.ReadHeader(buffered); err != nil {
		return nil
	}
	consumed := len(raw) - source.Len() - buffered.Buffered()
	return bytes.Clone(raw[:consumed])
}

func ReferenceIDsFromHeaders(values map[string][]string) []string {
	var header message.Header
	for key, list := range values {
		for _, value := range list {
			header.Add(key, value)
		}
	}
	return referenceIDs(mail.Header{Header: header})
}

func referenceIDs(header mail.Header) []string {
	if references, err := header.MsgIDList("References"); err == nil && len(references) > 0 {
		return references
	}
	if inReplyTo, err := header.MsgIDList("In-Reply-To"); err == nil && len(inReplyTo) > 0 {
		return inReplyTo[:1]
	}
	return []string{}
}
