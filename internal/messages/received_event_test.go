package messages_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/zephyraoss/haitatsu/internal/database/ent"
	"github.com/zephyraoss/haitatsu/internal/database/ent/eventlog"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailboxmessage"
	"github.com/zephyraoss/haitatsu/internal/events"
	"github.com/zephyraoss/haitatsu/internal/messages"
	"github.com/zephyraoss/haitatsu/internal/metrics"
	"github.com/zephyraoss/haitatsu/internal/routing"
	"github.com/zephyraoss/haitatsu/internal/spam"
	"github.com/zephyraoss/haitatsu/internal/testutil"
)

func TestMessageReceivedEventCarriesMailboxMessageIDs(t *testing.T) {
	ctx := context.Background()
	client, _ := testutil.NewClient(t)
	store := testutil.NewMailStore(t, client)
	alice := testutil.SeedMailbox(t, store, "alice@example.test")
	bob := testutil.SeedMailbox(t, store, "bob@example.test")
	svc := messages.NewService(client, testutil.NewFakeStore(), store, events.New(client), nil, metrics.New(), "mx.test", "node")
	recipients := []routing.Result{
		{OriginalRecipient: "alice@example.test", BaseRecipient: "alice@example.test", Mailboxes: []*ent.Mailbox{alice}},
		{OriginalRecipient: "team@example.test", BaseRecipient: "team@example.test", Mailboxes: []*ent.Mailbox{alice, bob}},
	}
	msg, err := svc.Deliver(ctx, testutil.RawMessage("hello"), recipients, spam.Assessment{})
	if err != nil {
		t.Fatal(err)
	}
	items, err := client.MailboxMessage.Query().Where(mailboxmessage.MessageIDEQ(msg.ID)).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for _, item := range items {
		want[item.MailboxID] = item.ID
	}
	logs, err := client.EventLog.Query().Where(eventlog.EventTypeEQ(events.MessageReceived)).Order(ent.Asc(eventlog.FieldCreatedAt), ent.Asc(eventlog.FieldID)).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 2 {
		t.Fatalf("events = %d, want 2", len(logs))
	}
	wantMailboxes := [][]string{{alice.ID}, {alice.ID, bob.ID}}
	for i, log := range logs {
		encoded, err := json.Marshal(log.Payload["deliveries"])
		if err != nil {
			t.Fatal(err)
		}
		var deliveries []struct {
			MailboxID        string `json:"mailbox_id"`
			MailboxMessageID string `json:"mailbox_message_id"`
		}
		if err := json.Unmarshal(encoded, &deliveries); err != nil {
			t.Fatal(err)
		}
		if len(deliveries) != len(wantMailboxes[i]) {
			t.Fatalf("event %d deliveries = %+v", i, deliveries)
		}
		for j, delivery := range deliveries {
			if delivery.MailboxID != wantMailboxes[i][j] || delivery.MailboxMessageID != want[delivery.MailboxID] {
				t.Fatalf("event %d delivery %d = %+v, want mailbox %s item %s", i, j, delivery, wantMailboxes[i][j], want[wantMailboxes[i][j]])
			}
		}
	}
}
