package events

import (
	"context"

	"github.com/zephyraoss/haitatsu/internal/database/ent"
	"github.com/zephyraoss/haitatsu/internal/routing"
)

const MessageReceived = "message.received"
const MessageRouted = "message.routed"
const MessageBounced = "message.bounced"
const MailboxExportCompleted = "mailbox.export_completed"
const MailboxExportFailed = "mailbox.export_failed"
const MailboxImportCompleted = "mailbox.import_completed"
const MailboxImportFailed = "mailbox.import_failed"

type Service struct {
	client *ent.Client
	wake   func()
}

func New(client *ent.Client) *Service {
	return &Service{client: client}
}

// OnQueued registers a callback invoked after every event log row is created.
func (s *Service) OnQueued(fn func()) {
	s.wake = fn
}

func (s *Service) notify() {
	if s.wake != nil {
		s.wake()
	}
}

func (s *Service) EmitMessageReceived(ctx context.Context, msg *ent.Message, recipients []routing.Result, mailboxMessageIDs map[string]string) error {
	for _, recipient := range recipients {
		mailboxIDs := deliveredMailboxIDs(recipient.Mailboxes)
		payload := map[string]any{
			"event":                MessageReceived,
			"routing_rule_id":      "",
			"trace_id":             msg.TraceID,
			"message_id":           msg.ID,
			"original_rcpt":        recipient.OriginalRecipient,
			"base_rcpt":            recipient.BaseRecipient,
			"plus_tag":             recipient.PlusTag,
			"default_destinations": mailboxIDs,
			"deliveries":           recipientDeliveries(mailboxIDs, mailboxMessageIDs),
		}
		create := s.client.EventLog.Create().SetEventType(MessageReceived).SetTraceID(msg.TraceID).SetMessageID(msg.ID).SetPayload(payload)
		if len(mailboxIDs) == 1 {
			create.SetMailboxID(mailboxIDs[0])
		}
		if _, err := create.Save(ctx); err != nil {
			return err
		}
		s.notify()
	}
	return nil
}

func (s *Service) Emit(ctx context.Context, eventType string, mailboxID string, payload map[string]any) error {
	create := s.client.EventLog.Create().SetEventType(eventType).SetPayload(payload)
	if mailboxID != "" {
		create.SetMailboxID(mailboxID)
	}
	if messageID, _ := payload["message_id"].(string); messageID != "" {
		create.SetMessageID(messageID)
	}
	if traceID, _ := payload["trace_id"].(string); traceID != "" {
		create.SetTraceID(traceID)
	}
	if _, err := create.Save(ctx); err != nil {
		return err
	}
	s.notify()
	return nil
}

func deliveredMailboxIDs(mailboxes []*ent.Mailbox) []string {
	ids := make([]string, 0, len(mailboxes))
	for _, mailbox := range mailboxes {
		ids = append(ids, mailbox.ID)
	}
	return ids
}

func recipientDeliveries(mailboxIDs []string, mailboxMessageIDs map[string]string) []map[string]string {
	deliveries := make([]map[string]string, 0, len(mailboxIDs))
	for _, mailboxID := range mailboxIDs {
		if mailboxMessageID, ok := mailboxMessageIDs[mailboxID]; ok {
			deliveries = append(deliveries, map[string]string{"mailbox_id": mailboxID, "mailbox_message_id": mailboxMessageID})
		}
	}
	return deliveries
}
