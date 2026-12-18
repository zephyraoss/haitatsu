package imapserver

import (
	"bufio"
	"bytes"
	"context"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	goimapserver "github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-message/textproto"

	"github.com/zephyraoss/haitatsu/internal/database/ent"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailboxmessage"
	"github.com/zephyraoss/haitatsu/internal/database/ent/message"
	"github.com/zephyraoss/haitatsu/internal/mailparse"
	"github.com/zephyraoss/haitatsu/internal/mailstore"
)

const fetchBatchSize = 500

func (s *session) Fetch(w *goimapserver.FetchWriter, numSet imap.NumSet, options *imap.FetchOptions) error {
	return s.fetch(w, numSet, options, 0)
}

func (s *session) fetch(w *goimapserver.FetchWriter, numSet imap.NumSet, options *imap.FetchOptions, matchedUID uint32) error {
	if s.view == nil {
		return errNotSelected
	}
	ctx := context.Background()
	var selected []int
	if options.ChangedSince != 0 {
		if err := s.resync(ctx, w.Updates(), syncMode{exists: true, deferFlags: true, force: true}); err != nil {
			return err
		}
		if options.Vanished {
			uids, err := s.vanished(ctx, numSet.(imap.UIDSet), options.ChangedSince, matchedUID)
			if err != nil {
				return err
			}
			if err := w.WriteVanishedEarlier(uids); err != nil {
				return err
			}
		}
		var err error
		selected, err = s.changedIndexes(ctx, numSet, options.ChangedSince)
		if err != nil {
			return err
		}
	} else if err := s.resync(ctx, nil, syncMode{}); err != nil {
		return err
	}
	needsBlob := needsFullMessage(options)
	needsHeader := options.Envelope || len(options.BodySection) > 0
	needsMessage := needsBlob || needsHeader || options.RFC822Size
	needsItem := options.InternalDate
	if options.ChangedSince == 0 {
		selected = s.view.selected(numSet)
	}
	condStore := s.conn.EnabledCaps().Has(imap.CapCondStore)
	var (
		itemsByID map[string]*ent.MailboxMessage
		msgsByID  map[string]*ent.Message
		err       error
	)
	if needsItem {
		if itemsByID, err = s.loadMailboxMessages(ctx, selected); err != nil {
			return err
		}
	}
	if needsMessage {
		if msgsByID, err = s.loadMessages(ctx, selected, needsHeader); err != nil {
			return err
		}
	}
	for _, index := range selected {
		item := s.view.entries[index]
		if item.gone {
			continue
		}
		seq := uint32(index + 1)
		writer := w.CreateMessage(seq)
		writer.WriteUID(imap.UID(item.uid))
		writeFlags := options.Flags
		if needsItem {
			mm, ok := itemsByID[item.itemID]
			if !ok {
				_ = writer.Close()
				continue
			}
			writer.WriteInternalDate(mm.CreatedAt)
		}
		if needsMessage {
			msg, ok := msgsByID[item.messageID]
			if !ok {
				_ = writer.Close()
				continue
			}
			if options.RFC822Size {
				writer.WriteRFC822Size(msg.SizeBytes)
			}
			needsSource := needsBlob || len(options.BodySection) > 0 || (options.Envelope && msg.HeaderBlock == nil && len(msg.Headers) == 0)
			if options.Envelope && !needsSource {
				writer.WriteEnvelope(goimapserver.ExtractEnvelope(envelopeHeader(msg)))
			}
			if needsSource {
				source, err := s.messageSource(ctx, msg, needsBlob)
				if err != nil {
					return err
				}
				if err := writeBody(writer, source, options); err != nil {
					return err
				}
				if !item.flags.Seen && !s.readOnly && marksSeen(options) {
					if _, err := s.changeFlags(ctx, []int{index}, nil, func(f *mailstore.Flags) { f.Seen = true }); err != nil {
						_ = writer.Close()
						return err
					}
					writeFlags = true
				}
			}
		}
		item = s.view.entries[index]
		if writeFlags {
			writer.WriteFlags(imapFlags(item.flags))
			delete(s.view.pendingFlags, item.uid)
		}
		if options.ModSeq || condStore {
			writer.WriteModSeq(item.modSeq)
		}
		if err := writer.Close(); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) loadMailboxMessages(ctx context.Context, selected []int) (map[string]*ent.MailboxMessage, error) {
	ids := make([]string, 0, len(selected))
	for _, index := range selected {
		if item := s.view.entries[index]; !item.gone {
			ids = append(ids, item.itemID)
		}
	}
	result := make(map[string]*ent.MailboxMessage, len(ids))
	for start := 0; start < len(ids); start += fetchBatchSize {
		rows, err := s.client.MailboxMessage.Query().Where(mailboxmessage.IDIn(ids[start:min(start+fetchBatchSize, len(ids))]...)).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			result[row.ID] = row
		}
	}
	return result, nil
}

func needsFullMessage(options *imap.FetchOptions) bool {
	if options.BodyStructure != nil || len(options.BinarySection) > 0 || len(options.BinarySectionSize) > 0 {
		return true
	}
	for _, section := range options.BodySection {
		if len(section.Part) > 0 || section.Specifier != imap.PartSpecifierHeader {
			return true
		}
	}
	return false
}

func (s *session) messageSource(ctx context.Context, msg *ent.Message, needsBlob bool) ([]byte, error) {
	if !needsBlob && msg.HeaderBlock != nil {
		return msg.HeaderBlock, nil
	}
	raw, err := s.blobs.GetMessage(ctx, msg.BlobKey)
	if err != nil {
		return nil, err
	}
	if msg.HeaderBlock == nil {
		s.saveHeaderBlock(ctx, msg, raw)
	}
	return raw, nil
}

func (s *session) saveHeaderBlock(ctx context.Context, msg *ent.Message, raw []byte) {
	block := mailparse.HeaderBlock(raw)
	if block == nil {
		return
	}
	if err := s.client.Message.UpdateOneID(msg.ID).SetHeaderBlock(block).Exec(ctx); err != nil {
		slog.Warn("store imap header block failed", "message_id", msg.ID, "error", err)
		return
	}
	msg.HeaderBlock = block
}

func envelopeHeader(msg *ent.Message) textproto.Header {
	if msg.HeaderBlock != nil {
		return messageHeader(msg.HeaderBlock)
	}
	return storedHeader(msg.Headers)
}

func (s *session) loadMessages(ctx context.Context, selected []int, withHeader bool) (map[string]*ent.Message, error) {
	seen := make(map[string]struct{}, len(selected))
	ids := make([]string, 0, len(selected))
	for _, index := range selected {
		item := s.view.entries[index]
		if item.gone {
			continue
		}
		if _, ok := seen[item.messageID]; ok {
			continue
		}
		seen[item.messageID] = struct{}{}
		ids = append(ids, item.messageID)
	}
	fields := []string{message.FieldID, message.FieldBlobKey, message.FieldSizeBytes}
	if withHeader {
		fields = append(fields, message.FieldHeaders, message.FieldHeaderBlock)
	}
	result := make(map[string]*ent.Message, len(ids))
	for start := 0; start < len(ids); start += fetchBatchSize {
		rows, err := s.client.Message.Query().
			Where(message.IDIn(ids[start:min(start+fetchBatchSize, len(ids))]...)).
			Select(fields...).
			All(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			result[row.ID] = row
		}
	}
	return result, nil
}

func storedHeader(values map[string][]string) textproto.Header {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var header textproto.Header
	for _, key := range keys {
		for _, value := range values[key] {
			header.Add(key, value)
		}
	}
	return header
}

func marksSeen(options *imap.FetchOptions) bool {
	for _, section := range options.BodySection {
		if !section.Peek {
			return true
		}
	}
	for _, section := range options.BinarySection {
		if !section.Peek {
			return true
		}
	}
	return false
}

func writeBody(writer *goimapserver.FetchResponseWriter, raw []byte, options *imap.FetchOptions) error {
	if options.Envelope {
		writer.WriteEnvelope(goimapserver.ExtractEnvelope(messageHeader(raw)))
	}
	if options.BodyStructure != nil {
		writer.WriteBodyStructure(goimapserver.ExtractBodyStructure(bytes.NewReader(raw)))
	}
	for _, section := range options.BodySection {
		body := goimapserver.ExtractBodySection(bytes.NewReader(raw), section)
		part := writer.WriteBodySection(section, int64(len(body)))
		if _, err := part.Write(body); err != nil {
			return err
		}
		if err := part.Close(); err != nil {
			return err
		}
	}
	for _, section := range options.BinarySection {
		body := goimapserver.ExtractBodySection(bytes.NewReader(raw), &imap.FetchItemBodySection{Part: section.Part, Partial: section.Partial, Peek: section.Peek})
		part := writer.WriteBinarySection(section, int64(len(body)))
		if _, err := part.Write(body); err != nil {
			return err
		}
		if err := part.Close(); err != nil {
			return err
		}
	}
	for _, section := range options.BinarySectionSize {
		body := goimapserver.ExtractBodySection(bytes.NewReader(raw), &imap.FetchItemBodySection{Part: section.Part})
		writer.WriteBinarySectionSize(section, uint32(len(body)))
	}
	return nil
}

func messageHeader(raw []byte) textproto.Header {
	header, err := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(raw)))
	if err != nil {
		return textproto.Header{}
	}
	return header
}

func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func containsFold(haystack, needle string) bool {
	return strings.Contains(strings.ToLower(haystack), strings.ToLower(needle))
}
