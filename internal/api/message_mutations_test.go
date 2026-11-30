package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/zephyraoss/haitatsu/internal/config"
	"github.com/zephyraoss/haitatsu/internal/database"
	"github.com/zephyraoss/haitatsu/internal/database/ent"
	"github.com/zephyraoss/haitatsu/internal/mailstore"
	"github.com/zephyraoss/haitatsu/internal/testutil"
)

type mutationFixture struct {
	t      *testing.T
	client *ent.Client
	store  *mailstore.Store
	app    *fiber.App
}

func newMutationFixture(t *testing.T) *mutationFixture {
	t.Helper()
	ctx := context.Background()
	dbClient, err := database.Open(ctx, config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "haitatsu.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dbClient.Close() })
	if err := dbClient.RunMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	client := dbClient.Ent()
	store := testutil.NewMailStore(t, client)
	app := fiber.New()
	cfg := &config.Config{}
	cfg.API.ServiceToken = "test-token"
	cfg.Database.Driver = "sqlite"
	Register(app, client, dbClient.SQL(), testutil.NewFakeStore(), store, nil, config.NewHolder(cfg), nil)
	return &mutationFixture{t: t, client: client, store: store, app: app}
}

func (f *mutationFixture) deliver(mbox *ent.Mailbox, subject string, size int64) *ent.MailboxMessage {
	f.t.Helper()
	ctx := context.Background()
	msg, err := f.client.Message.Create().
		SetTraceID("trace-" + subject).
		SetBlobKey(subject + ".eml").
		SetSha256("sha-" + subject).
		SetSizeBytes(size).
		SetSubject(subject).
		Save(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	inbox := f.folder(mbox, "INBOX")
	item, err := f.store.Attach(ctx, mailstore.Attach{MailboxID: mbox.ID, MessageID: msg.ID, FolderID: inbox.ID, SizeBytes: size, OriginalRcpt: mbox.PrimaryAddress, BaseRcpt: mbox.PrimaryAddress})
	if err != nil {
		f.t.Fatal(err)
	}
	return item
}

func (f *mutationFixture) folder(mbox *ent.Mailbox, name string) *ent.Folder {
	f.t.Helper()
	folder, err := f.store.FolderByName(context.Background(), mbox.ID, name)
	if err != nil {
		f.t.Fatal(err)
	}
	return folder
}

func (f *mutationFixture) do(method string, path string, body any) (int, json.RawMessage) {
	f.t.Helper()
	var payload bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&payload).Encode(body); err != nil {
			f.t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, "/api/v1"+path, &payload)
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	res, err := f.app.Test(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	_ = json.NewDecoder(res.Body).Decode(&envelope)
	return res.StatusCode, envelope.Data
}

func (f *mutationFixture) reload(item *ent.MailboxMessage) *ent.MailboxMessage {
	f.t.Helper()
	fresh, err := f.client.MailboxMessage.Get(context.Background(), item.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return fresh
}

func (f *mutationFixture) listIDs(mbox *ent.Mailbox, query url.Values) []string {
	f.t.Helper()
	status, body := f.do("GET", "/mailboxes/"+mbox.ID+"/messages?"+query.Encode(), nil)
	if status != fiber.StatusOK {
		f.t.Fatalf("list status = %d", status)
	}
	var items []mailboxMessageResponse
	if err := json.Unmarshal(body, &items); err != nil {
		f.t.Fatal(err)
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.MailboxMessage.ID)
	}
	slices.Sort(ids)
	return ids
}

func TestUpdateMessageAddsAndRemovesKeywords(t *testing.T) {
	f := newMutationFixture(t)
	mbox := testutil.SeedMailbox(t, f.store, "hello@example.test")
	item := f.deliver(mbox, "claim-me", 10)
	if _, err := f.store.SetFlags(context.Background(), item, mailstore.Flags{Keywords: []string{"$Label1", "$Assignee_old"}}); err != nil {
		t.Fatal(err)
	}

	status, _ := f.do("PATCH", "/messages/"+item.ID, map[string]any{
		"read":            true,
		"add_keywords":    []string{"$Claimed", "$Assignee_maya"},
		"remove_keywords": []string{"$assignee_OLD"},
	})
	if status != fiber.StatusOK {
		t.Fatalf("status = %d", status)
	}
	got := f.reload(item)
	if !got.Read || !slices.Equal(got.Keywords, []string{"$Label1", "$Claimed", "$Assignee_maya"}) {
		t.Fatalf("read = %v keywords = %v", got.Read, got.Keywords)
	}

	status, _ = f.do("PATCH", "/messages/"+item.ID, map[string]any{"add_keywords": []string{"$claimed"}})
	if status != fiber.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if got := f.reload(item); len(got.Keywords) != 3 {
		t.Fatalf("keywords after duplicate add = %v", got.Keywords)
	}
}

func TestUpdateMessageRejectsInvalidKeywords(t *testing.T) {
	f := newMutationFixture(t)
	mbox := testutil.SeedMailbox(t, f.store, "hello@example.test")
	item := f.deliver(mbox, "bad-keyword", 10)
	for _, body := range []map[string]any{
		{"add_keywords": []string{"has space"}},
		{"add_keywords": []string{`\Seen`}},
		{"remove_keywords": []string{""}},
		{"keywords": []string{"ok"}, "add_keywords": []string{"also"}},
	} {
		if status, _ := f.do("PATCH", "/messages/"+item.ID, body); status != fiber.StatusBadRequest {
			t.Fatalf("body %v status = %d, want 400", body, status)
		}
	}
}

func TestListMessagesFiltersByKeyword(t *testing.T) {
	f := newMutationFixture(t)
	mbox := testutil.SeedMailbox(t, f.store, "hello@example.test")
	mine := f.deliver(mbox, "mine", 10)
	theirs := f.deliver(mbox, "theirs", 10)
	open := f.deliver(mbox, "open", 10)
	ctx := context.Background()
	if _, err := f.store.SetFlags(ctx, mine, mailstore.Flags{Keywords: []string{"$Claimed", "$Assignee_maya"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetFlags(ctx, theirs, mailstore.Flags{Keywords: []string{"$Claimed", "$Assignee_tomas"}}); err != nil {
		t.Fatal(err)
	}

	sorted := func(ids ...string) []string {
		slices.Sort(ids)
		return ids
	}
	if got := f.listIDs(mbox, url.Values{"keyword": {"$Assignee_maya"}}); !slices.Equal(got, sorted(mine.ID)) {
		t.Fatalf("mine = %v", got)
	}
	if got := f.listIDs(mbox, url.Values{"not_keyword": {"$Claimed"}}); !slices.Equal(got, sorted(open.ID)) {
		t.Fatalf("unassigned = %v", got)
	}
	if got := f.listIDs(mbox, url.Values{"q": {"keyword:$Claimed"}}); !slices.Equal(got, sorted(mine.ID, theirs.ID)) {
		t.Fatalf("search claimed = %v", got)
	}
}

func TestCopyMessageAcrossMailboxes(t *testing.T) {
	f := newMutationFixture(t)
	hello := testutil.SeedMailbox(t, f.store, "hello@example.test")
	billing := testutil.SeedMailbox(t, f.store, "billing@example.test")
	item := f.deliver(hello, "invoice", 40)
	if _, err := f.store.SetFlags(context.Background(), item, mailstore.Flags{Seen: true, Keywords: []string{"$Claimed"}}); err != nil {
		t.Fatal(err)
	}

	status, body := f.do("POST", "/messages/"+item.ID+"/copy", map[string]any{"folder_id": f.folder(billing, "INBOX").ID, "remove_source": true})
	if status != fiber.StatusCreated {
		t.Fatalf("copy status = %d", status)
	}
	var copied ent.MailboxMessage
	if err := json.Unmarshal(body, &copied); err != nil {
		t.Fatal(err)
	}
	if copied.MailboxID != billing.ID || !copied.Read || !slices.Equal(copied.Keywords, []string{"$Claimed"}) {
		t.Fatalf("copied = %+v", copied)
	}
	if f.reload(item).DeletedAt == nil {
		t.Fatal("source was not removed")
	}
	assertUsedBytes(t, f.client, hello.ID, 0)
	assertUsedBytes(t, f.client, billing.ID, 40)

	status, _ = f.do("POST", "/messages/"+copied.ID+"/copy", map[string]any{"folder_id": f.folder(hello, "Archive").ID, "remove_source": true})
	if status != fiber.StatusCreated {
		t.Fatalf("copy back status = %d", status)
	}
	revived := f.reload(item)
	if revived.DeletedAt != nil || revived.FolderID != f.folder(hello, "Archive").ID {
		t.Fatalf("source row not revived into Archive: %+v", revived)
	}
	assertUsedBytes(t, f.client, hello.ID, 40)
	assertUsedBytes(t, f.client, billing.ID, 0)
}

func TestCopyMessageRejectsSameMailboxAndDuplicates(t *testing.T) {
	f := newMutationFixture(t)
	hello := testutil.SeedMailbox(t, f.store, "hello@example.test")
	billing := testutil.SeedMailbox(t, f.store, "billing@example.test")
	item := f.deliver(hello, "dup", 10)

	if status, _ := f.do("POST", "/messages/"+item.ID+"/copy", map[string]any{"folder_id": f.folder(hello, "Archive").ID}); status != fiber.StatusBadRequest {
		t.Fatalf("same mailbox status = %d, want 400", status)
	}
	if status, _ := f.do("POST", "/messages/"+item.ID+"/copy", map[string]any{"folder_id": f.folder(billing, "INBOX").ID}); status != fiber.StatusCreated {
		t.Fatalf("first copy status = %d", status)
	}
	if f.reload(item).DeletedAt != nil {
		t.Fatal("plain copy removed the source")
	}
	if status, _ := f.do("POST", "/messages/"+item.ID+"/copy", map[string]any{"folder_id": f.folder(billing, "INBOX").ID}); status != fiber.StatusConflict {
		t.Fatalf("duplicate copy status = %d, want 409", status)
	}
}

func TestCopyMessageEnforcesTargetQuota(t *testing.T) {
	f := newMutationFixture(t)
	hello := testutil.SeedMailbox(t, f.store, "hello@example.test")
	billing := testutil.SeedMailbox(t, f.store, "billing@example.test")
	if _, err := f.client.Mailbox.UpdateOneID(billing.ID).SetQuotaBytes(5).Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	item := f.deliver(hello, "big", 10)
	if status, _ := f.do("POST", "/messages/"+item.ID+"/copy", map[string]any{"folder_id": f.folder(billing, "INBOX").ID, "remove_source": true}); status != fiber.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", status)
	}
	if f.reload(item).DeletedAt != nil {
		t.Fatal("source removed despite failed copy")
	}
}

func assertUsedBytes(t *testing.T, client *ent.Client, mailboxID string, want int64) {
	t.Helper()
	mbox, err := client.Mailbox.Get(context.Background(), mailboxID)
	if err != nil {
		t.Fatal(err)
	}
	if mbox.UsedBytes != want {
		t.Fatalf("mailbox %s used_bytes = %d, want %d", mbox.PrimaryAddress, mbox.UsedBytes, want)
	}
}
