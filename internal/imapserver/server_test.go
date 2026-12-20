package imapserver_test

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	passwordauth "github.com/zephyraoss/haitatsu/internal/auth"
	"github.com/zephyraoss/haitatsu/internal/config"
	"github.com/zephyraoss/haitatsu/internal/database/ent"
	"github.com/zephyraoss/haitatsu/internal/ids"
	"github.com/zephyraoss/haitatsu/internal/imapserver"
	"github.com/zephyraoss/haitatsu/internal/mailparse"
	"github.com/zephyraoss/haitatsu/internal/mailstore"
	"github.com/zephyraoss/haitatsu/internal/metrics"
	"github.com/zephyraoss/haitatsu/internal/testutil"
)

const testPassword = "correct-horse-battery"

type harness struct {
	t      *testing.T
	client *ent.Client
	store  *mailstore.Store
	blobs  *testutil.FakeStore
	mbox   *ent.Mailbox
	addr   string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	client, _ := testutil.NewClient(t)
	store := testutil.NewMailStore(t, client)
	blobs := testutil.NewFakeStore()
	mbox := testutil.SeedMailbox(t, store, "alice@example.test")
	hash, err := passwordauth.HashPassword(testPassword)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.AppPassword.Create().SetMailboxID(mbox.ID).SetName("test").SetHash(hash).SetScopes([]string{"imap"}).Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := imapserver.New(config.IMAPConfig{Addr: listener.Addr().String(), AllowInsecureAuth: true}, nil, client, blobs, store, metrics.New(), imapserver.Options{MaxConnectionsPerIP: 10, AppendLimit: 1 << 20})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })
	return &harness{t: t, client: client, store: store, blobs: blobs, mbox: mbox, addr: listener.Addr().String()}
}

func (h *harness) deliver(folderName string, subject string, flags mailstore.Flags) *ent.MailboxMessage {
	h.t.Helper()
	return h.deliverWithFlags(folderName, testutil.RawMessage(subject), flags)
}

func (h *harness) deliverRaw(folderName string, raw []byte) *ent.MailboxMessage {
	h.t.Helper()
	return h.deliverWithFlags(folderName, raw, mailstore.Flags{})
}

func (h *harness) deliverWithFlags(folderName string, raw []byte, flags mailstore.Flags) *ent.MailboxMessage {
	h.t.Helper()
	ctx := context.Background()
	metadata := mailparse.Parse(raw)
	key := "blob-" + ids.New().String()
	_ = h.blobs.PutMessage(ctx, key, raw)
	msg, err := h.client.Message.Create().SetID(ids.New().String()).SetTraceID("t").SetBlobKey(key).SetSha256(ids.New().String()).SetSizeBytes(int64(len(raw))).SetSubject(metadata.Subject).SetFromAddresses(metadata.From).SetToAddresses(metadata.To).SetHeaders(metadata.Headers).SetRfcMessageID(metadata.RFCMessageID).SetDate(*metadata.Date).Save(ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	folder, err := h.store.FolderByName(ctx, h.mbox.ID, folderName)
	if err != nil {
		h.t.Fatal(err)
	}
	item, err := h.store.Attach(ctx, mailstore.Attach{MailboxID: h.mbox.ID, MessageID: msg.ID, FolderID: folder.ID, SizeBytes: int64(len(raw)), Flags: flags})
	if err != nil {
		h.t.Fatal(err)
	}
	return item
}

func (h *harness) dial(handler *imapclient.UnilateralDataHandler) *imapclient.Client {
	h.t.Helper()
	client, err := imapclient.DialInsecure(h.addr, &imapclient.Options{UnilateralDataHandler: handler})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = client.Close() })
	if err := client.Login("alice@example.test", testPassword).Wait(); err != nil {
		h.t.Fatal(err)
	}
	return client
}

func TestLoginRejectsBadPassword(t *testing.T) {
	h := newHarness(t)
	client, err := imapclient.DialInsecure(h.addr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Login("alice@example.test", "wrong").Wait(); err == nil {
		t.Fatal("bad password should fail")
	}
}

func TestLockoutIsScopedToUsername(t *testing.T) {
	h := newHarness(t)
	bob := testutil.SeedMailbox(t, h.store, "bob@example.test")
	hash, err := passwordauth.HashPassword(testPassword)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.AppPassword.Create().SetMailboxID(bob.ID).SetName("test").SetHash(hash).SetScopes([]string{"imap"}).Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if err := h.login("alice@example.test", "wrong"); err == nil {
			t.Fatal("bad password should fail")
		}
	}
	if err := h.login("ALICE@example.test", testPassword); err == nil {
		t.Fatal("locked account should stay locked under a different spelling")
	}
	if err := h.login("bob@example.test", testPassword); err != nil {
		t.Fatalf("other account on the same address should not be locked: %v", err)
	}
}

func (h *harness) login(username, password string) error {
	h.t.Helper()
	client, err := imapclient.DialInsecure(h.addr, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	defer client.Close()
	return client.Login(username, password).Wait()
}

func TestUIDsAreStableAcrossExpunge(t *testing.T) {
	h := newHarness(t)
	h.deliver("INBOX", "one", mailstore.Flags{})
	h.deliver("INBOX", "two", mailstore.Flags{})
	h.deliver("INBOX", "three", mailstore.Flags{})
	client := h.dial(nil)

	selected, err := client.Select("INBOX", nil).Wait()
	if err != nil {
		t.Fatal(err)
	}
	if selected.NumMessages != 3 || selected.UIDNext != 4 || selected.UIDValidity == 0 {
		t.Fatalf("select data = %+v", selected)
	}
	if _, err := client.Store(imap.SeqSetNum(2), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Collect(); err != nil {
		t.Fatal(err)
	}
	expunged, err := client.Expunge().Collect()
	if err != nil {
		t.Fatal(err)
	}
	if len(expunged) != 1 || expunged[0] != 2 {
		t.Fatalf("expunged = %v", expunged)
	}
	fetched, err := client.Fetch(imap.SeqSetNum(1, 2), &imap.FetchOptions{UID: true, Envelope: true}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if len(fetched) != 2 || fetched[0].UID != 1 || fetched[1].UID != 3 {
		t.Fatalf("uids after expunge = %d,%d (want 1,3)", fetched[0].UID, fetched[1].UID)
	}
	if fetched[1].Envelope.Subject != "three" {
		t.Fatalf("seq 2 should now be subject three, got %q", fetched[1].Envelope.Subject)
	}
	trash, _ := client.Status("Trash", &imap.StatusOptions{NumMessages: true}).Wait()
	if *trash.NumMessages != 1 {
		t.Fatal("expunge from INBOX should move to Trash")
	}
	var uidSet imap.UIDSet
	uidSet.AddNum(3)
	byUID, err := client.Fetch(uidSet, &imap.FetchOptions{Flags: true, RFC822Size: true}).Collect()
	if err != nil || len(byUID) != 1 || byUID[0].SeqNum != 2 || byUID[0].RFC822Size == 0 {
		t.Fatalf("uid fetch = %+v err=%v", byUID, err)
	}
}

func TestFlagsOnlyFetchDoesNotTouchBlobStore(t *testing.T) {
	h := newHarness(t)
	for i := range 5 {
		h.deliver("INBOX", strings.Repeat("m", i+1), mailstore.Flags{})
	}
	client := h.dial(nil)
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	before := h.blobs.Gets
	var all imap.SeqSet
	all.AddRange(1, 0)
	if _, err := client.Fetch(all, &imap.FetchOptions{UID: true, Flags: true, RFC822Size: true, InternalDate: true}).Collect(); err != nil {
		t.Fatal(err)
	}
	if h.blobs.Gets != before {
		t.Fatalf("metadata-only fetch hit blob store %d times", h.blobs.Gets-before)
	}
	envelopes, err := client.Fetch(all, &imap.FetchOptions{UID: true, Envelope: true}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if h.blobs.Gets != before {
		t.Fatalf("envelope fetch hit blob store %d times", h.blobs.Gets-before)
	}
	if len(envelopes) != 5 || envelopes[2].Envelope.Subject != "mmm" {
		t.Fatalf("unexpected envelopes: %+v", envelopes)
	}
	msgs, err := client.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{{Peek: true}}}).Collect()
	if err != nil || len(msgs) != 1 || h.blobs.Gets != before+1 {
		t.Fatalf("body fetch should load exactly one blob: gets=%d err=%v", h.blobs.Gets-before, err)
	}
	if !strings.Contains(string(msgs[0].BodySection[0].Bytes), "body of m") {
		t.Fatalf("unexpected body %q", msgs[0].BodySection[0].Bytes)
	}
}

func highest(t *testing.T, client *imapclient.Client, name string) uint64 {
	t.Helper()
	status, err := client.Status(name, &imap.StatusOptions{HighestModSeq: true}).Wait()
	if err != nil || status.HighestModSeq == 0 {
		t.Fatalf("STATUS %s = %+v err=%v", name, status, err)
	}
	return status.HighestModSeq
}

func TestCondStore(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	client := h.dial(nil)
	if !client.Caps().Has(imap.CapCondStore) || !client.Caps().Has(imap.CapQResync) {
		t.Fatalf("caps: %v", client.Caps())
	}
	last := map[string]uint64{}
	advanced := func(name string) uint64 {
		t.Helper()
		n := highest(t, client, name)
		if n <= last[name] {
			t.Fatalf("%s HIGHESTMODSEQ %d after %d", name, n, last[name])
		}
		last[name] = n
		return n
	}
	advanced("INBOX")
	one := h.deliver("INBOX", "one", mailstore.Flags{})
	advanced("INBOX")
	appendMessages(t, client, testMessage{id: "two@x", from: "b@example.test", subject: "two", date: "Mon, 03 Jan 2022 10:00:00 +0000"})
	before := advanced("INBOX")
	sel, err := client.Select("INBOX", &imap.SelectOptions{CondStore: true}).Wait()
	if err != nil || sel.HighestModSeq != before {
		t.Fatalf("select = %+v err=%v", sel, err)
	}
	advanced("Archive")
	if _, err := client.Copy(imap.SeqSetNum(1), "Archive").Wait(); err != nil {
		t.Fatal(err)
	}
	advanced("Archive")
	if _, err := h.store.SetFlags(ctx, one, mailstore.Flags{Seen: true}); err != nil {
		t.Fatal(err)
	}
	got, err := client.Fetch(imap.UIDSet{{Start: 1, Stop: 0}}, &imap.FetchOptions{Flags: true, ChangedSince: before}).Collect()
	after := advanced("INBOX")
	if err != nil || len(got) != 1 || got[0].UID != 1 || got[0].ModSeq != after || !containsFlag(got[0].Flags, imap.FlagSeen) {
		t.Fatalf("changed = %+v err=%v", got, err)
	}
	got, err = client.Fetch(imap.SeqSetNum(1, 2), &imap.FetchOptions{Flags: true, ChangedSince: after}).Collect()
	if err != nil || len(got) != 0 {
		t.Fatalf("equal modseq returned %+v err=%v", got, err)
	}
	criteria := &imap.SearchCriteria{ModSeq: &imap.SearchCriteriaModSeq{ModSeq: after}}
	search, err := client.Search(criteria, nil).Wait()
	if err != nil || search.ModSeq != after || search.All.String() != "1" {
		t.Fatalf("search = %+v err=%v", search, err)
	}
	search, err = client.UIDSearch(criteria, &imap.SearchOptions{ReturnAll: true, ReturnCount: true}).Wait()
	if err != nil || search.ModSeq != after || search.Count != 1 || search.All.String() != "1" {
		t.Fatalf("esearch = %+v err=%v", search, err)
	}
	if _, err := client.Move(imap.SeqSetNum(2), "Archive").Wait(); err != nil {
		t.Fatal(err)
	}
	advanced("INBOX")
	advanced("Archive")
	if _, err := client.Store(imap.UIDSetNum(1), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Collect(); err != nil {
		t.Fatal(err)
	}
	advanced("INBOX")
	if _, err := client.Expunge().Collect(); err != nil {
		t.Fatal(err)
	}
	advanced("INBOX")
	advanced("Trash")
	if err := h.store.SoftDelete(ctx, one); err != nil {
		t.Fatal(err)
	}
	advanced("Trash")
}

type wireSession struct {
	t *testing.T
	net.Conn
	reader *bufio.Reader
}

func (h *harness) wire() *wireSession {
	h.t.Helper()
	conn, err := net.DialTimeout("tcp", h.addr, 5*time.Second)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { conn.Close() })
	w := &wireSession{h.t, conn, bufio.NewReader(conn)}
	w.line()
	w.command("LOGIN alice@example.test "+testPassword, "a OK")
	return w
}

func (w *wireSession) line() string {
	w.t.Helper()
	if err := w.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		w.t.Fatal(err)
	}
	line, err := w.reader.ReadString('\n')
	if err != nil {
		w.t.Fatal(err)
	}
	return line
}

func (w *wireSession) command(cmd string, want ...string) string {
	w.t.Helper()
	if _, err := fmt.Fprintf(w, "a %s\r\n", cmd); err != nil {
		w.t.Fatal(err)
	}
	var reply strings.Builder
	for {
		line := w.line()
		reply.WriteString(line)
		if strings.HasPrefix(line, "a ") {
			break
		}
	}
	for _, part := range want {
		if !strings.Contains(reply.String(), part) {
			w.t.Fatalf("%s: missing %q in %s", cmd, part, reply.String())
		}
	}
	return reply.String()
}

func TestUnchangedSince(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	removed := h.deliver("INBOX", "one", mailstore.Flags{})
	two := h.deliver("INBOX", "two", mailstore.Flags{})
	three := h.deliver("INBOX", "three", mailstore.Flags{})
	if err := h.store.SoftDelete(ctx, removed); err != nil {
		t.Fatal(err)
	}
	w := h.wire()
	w.command("SELECT INBOX", "a OK")
	w.command("FETCH 1 MODSEQ", "HIGHESTMODSEQ", "UID 2", fmt.Sprintf("MODSEQ (%d)", two.ModSeq), "a OK")
	w.command(fmt.Sprintf("UID STORE 2:3 (UNCHANGEDSINCE %d) +FLAGS.SILENT (\\Seen)", two.ModSeq), "UID 2 MODSEQ", "a OK [MODIFIED 3]")
	w.command("STORE 1:2 (UNCHANGEDSINCE 0) +FLAGS (\\Flagged)", "a OK [MODIFIED 1:2]")
	if got := h.client.MailboxMessage.GetX(ctx, two.ID); !got.Read || got.Flagged {
		t.Fatalf("unexpected flags: %+v", got)
	}
	if got := h.client.MailboxMessage.GetX(ctx, three.ID); got.Read || got.Flagged || got.ModSeq != three.ModSeq {
		t.Fatalf("conflict wrote flags: %+v", got)
	}
	w.command("SEARCH OR UNSEEN MODSEQ \"/flags/\\\\Seen\" all 1", "* SEARCH 1 2 (MODSEQ", "a OK")
	w.command("UID SORT (DATE) UTF-8 MODSEQ 1", "* SORT 2 3 (MODSEQ", "a OK")
}

func TestQResync(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	first := h.deliver("INBOX", "one", mailstore.Flags{Deleted: true})
	second := h.deliver("INBOX", "two", mailstore.Flags{})
	third := h.deliver("INBOX", "three", mailstore.Flags{})
	fourth := h.deliver("INBOX", "four", mailstore.Flags{})
	inbox := h.client.Folder.GetX(ctx, first.FolderID)
	selectCmd := fmt.Sprintf("SELECT INBOX (QRESYNC (%d %d", inbox.UIDValidity, inbox.HighestModSeq)
	w := h.wire()
	w.command(selectCmd+"))", "a BAD")
	w.command("ENABLE QRESYNC", "* ENABLED QRESYNC", "a OK")
	w.command("SELECT INBOX", "HIGHESTMODSEQ", "a OK")
	w.command("UID EXPUNGE 1", "* VANISHED 1", "a OK [HIGHESTMODSEQ")
	w.command("UID MOVE 2 Archive", "* VANISHED 2", "a OK")
	if _, err := h.store.SetFlags(ctx, third, mailstore.Flags{Seen: true}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SoftDelete(ctx, fourth); err != nil {
		t.Fatal(err)
	}
	if err := h.client.MailboxMessage.DeleteOneID(fourth.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	reply := w.command(selectCmd+"))", "* VANISHED (EARLIER) 1:2,4", "* 1 FETCH (UID 3 FLAGS (\\Seen) MODSEQ", "a OK")
	if strings.Index(reply, "VANISHED") > strings.Index(reply, "FETCH") {
		t.Fatalf("out-of-order updates: %s", reply)
	}
	w.command(fmt.Sprintf("UID FETCH 2:3 FLAGS (CHANGEDSINCE %d VANISHED)", inbox.HighestModSeq), "* VANISHED (EARLIER) 2\r\n", "UID 3 FLAGS (\\Seen) MODSEQ", "a OK")
	reply = w.command(fmt.Sprintf("EXAMINE INBOX (QRESYNC (%d 1))", inbox.UIDValidity+1), "a OK [READ-ONLY]")
	if strings.Contains(reply, "VANISHED") || strings.Contains(reply, " FETCH ") {
		t.Fatalf("UIDVALIDITY mismatch: %s", reply)
	}
	if err := h.store.PruneExpunges(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if h.client.Expunge.Query().CountX(ctx) != 0 || h.client.Folder.GetX(ctx, inbox.ID).ModSeqFloor <= inbox.HighestModSeq {
		t.Fatal("history not pruned")
	}
	w.command(selectCmd+" 1:4294967295))", "* VANISHED (EARLIER) 1:2,4", "UID 3 FLAGS", "a OK")
	reply = w.command("UID FETCH * FLAGS (CHANGEDSINCE 1 VANISHED)", "UID 3 FLAGS", "a OK")
	if strings.Contains(reply, "VANISHED") {
		t.Fatalf("wildcard included deleted tail: %s", reply)
	}
	w.command(selectCmd+" 1:4 (1 3)))", "* VANISHED (EARLIER) 4\r\n", "a OK")
	w.command(selectCmd+" 1:4 (1:2 3)))", "a BAD")
	w.command(selectCmd+" 1:*))", "a BAD")
	w.command("FETCH 1 FLAGS (CHANGEDSINCE 1 VANISHED)", "a BAD")
	w.command("UID FETCH 1 FLAGS (VANISHED)", "a BAD")
	w.command("FETCH 1 FLAGS (CHANGEDSINCE 9223372036854775808)", "a BAD")
	if got := h.client.MailboxMessage.GetX(ctx, second.ID); got.FolderID == inbox.ID {
		t.Fatal("MOVE left original membership")
	}
}

func TestQResyncLabel(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	one := h.deliver("INBOX", "one", mailstore.Flags{})
	two := h.deliver("INBOX", "two", mailstore.Flags{})
	label, err := h.store.CreateLabel(ctx, h.mbox.ID, "Work")
	if err != nil {
		t.Fatal(err)
	}
	first, err := h.store.AddLabel(ctx, two, label.ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.store.AddLabel(ctx, one, label.ID)
	if err != nil || second.ModSeq <= first.ModSeq {
		t.Fatalf("link %+v err=%v", second, err)
	}
	w := h.wire()
	w.command("ENABLE QRESYNC CONDSTORE", "* ENABLED QRESYNC CONDSTORE", "a OK")
	w.command("SELECT Labels/Work", fmt.Sprintf("HIGHESTMODSEQ %d", second.ModSeq), "a OK")
	if _, err := h.store.UpdateFlags(ctx, two, func(f *mailstore.Flags) { f.Seen = true }); err != nil {
		t.Fatal(err)
	}
	updated := h.client.MailboxMessageLabel.GetX(ctx, first.ID)
	if updated.ModSeq <= second.ModSeq {
		t.Fatal("label version did not advance")
	}
	w.command(fmt.Sprintf("UID STORE 1:2 (UNCHANGEDSINCE %d) +FLAGS (\\Flagged)", second.ModSeq), "UID 2 FLAGS (\\Flagged) MODSEQ", "a OK [MODIFIED 1]")
	w.command(fmt.Sprintf("UID FETCH 1 FLAGS (CHANGEDSINCE %d)", second.ModSeq), fmt.Sprintf("UID 1 FLAGS (\\Seen) MODSEQ (%d)", updated.ModSeq), "a OK")
	if err := h.store.RemoveLabel(ctx, one, label.ID); err != nil {
		t.Fatal(err)
	}
	cmd := fmt.Sprintf("EXAMINE Labels/Work (QRESYNC (%d %d 1:2))", label.UIDValidity, second.ModSeq)
	w.command(cmd, "* VANISHED (EARLIER) 2", "UID 1 FLAGS (\\Seen) MODSEQ", "a OK")
	if err := h.store.SoftDelete(ctx, two); err != nil {
		t.Fatal(err)
	}
	w.command("NOOP", "* VANISHED 1", "a OK")
	w.command(cmd, "* VANISHED (EARLIER) 1:2", "a OK")
	if err := h.store.PruneExpunges(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	w.command(cmd, "* VANISHED (EARLIER) 1:2", "a OK")
	if _, err := h.store.Move(ctx, two, two.FolderID); err != nil {
		t.Fatal(err)
	}
	w.command(cmd, "* VANISHED (EARLIER) 1:2", "a OK")
	w.command("UID FETCH 1:* FLAGS", "UID 3 FLAGS", "a OK")
}

func TestQResyncDelayedExpunge(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	first := h.deliver("INBOX", "one", mailstore.Flags{})
	second := h.deliver("INBOX", "two", mailstore.Flags{})
	w := h.wire()
	w.command("ENABLE QRESYNC", "a OK")
	w.command("SELECT INBOX", "a OK")
	if err := h.store.SoftDelete(ctx, first); err != nil {
		t.Fatal(err)
	}
	updated, err := h.store.SetFlags(ctx, second, mailstore.Flags{Flagged: true})
	if err != nil {
		t.Fatal(err)
	}
	reply := w.command("FETCH 2 FLAGS", fmt.Sprintf("* 2 FETCH (UID 2 FLAGS (\\Flagged) MODSEQ (%d))", updated.ModSeq), fmt.Sprintf("[HIGHESTMODSEQ %d]", second.ModSeq), "a OK")
	if strings.Contains(reply, "VANISHED") {
		t.Fatalf("renumbered during FETCH: %s", reply)
	}
	w.command("NOOP", "* VANISHED 1", "a OK")
	w.command("FETCH 1 FLAGS", "* 1 FETCH (UID 2", "a OK")
}

func TestQResyncIdle(t *testing.T) {
	h := newHarness(t)
	item := h.deliver("INBOX", "one", mailstore.Flags{})
	w := h.wire()
	w.command("ENABLE QRESYNC", "a OK")
	w.command("SELECT INBOX", "a OK")
	if _, err := fmt.Fprint(w, "a IDLE\r\n"); err != nil || !strings.HasPrefix(w.line(), "+") {
		t.Fatalf("idle: %v", err)
	}
	updated, err := h.store.SetFlags(context.Background(), item, mailstore.Flags{Flagged: true})
	if err != nil {
		t.Fatal(err)
	}
	if line := w.line(); !strings.Contains(line, fmt.Sprintf("UID 1 FLAGS (\\Flagged) MODSEQ (%d)", updated.ModSeq)) {
		t.Fatalf("IDLE flags: %s", line)
	}
	if err := h.store.SoftDelete(context.Background(), item); err != nil {
		t.Fatal(err)
	}
	if line := w.line(); line != "* VANISHED 1\r\n" {
		t.Fatalf("IDLE removal: %s", line)
	}
	if _, err := fmt.Fprint(w, "DONE\r\n"); err != nil || !strings.HasPrefix(w.line(), "a OK") {
		t.Fatalf("idle end: %v", err)
	}
}

func TestSearchHonoursCriteria(t *testing.T) {
	h := newHarness(t)
	h.deliver("INBOX", "invoice for widgets", mailstore.Flags{Seen: true})
	h.deliver("INBOX", "lunch plans", mailstore.Flags{})
	h.deliver("INBOX", "invoice reminder", mailstore.Flags{Flagged: true})
	client := h.dial(nil)
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	unseen, err := client.UIDSearch(&imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagSeen}}, nil).Wait()
	if err != nil {
		t.Fatal(err)
	}
	if got := unseen.AllUIDs(); len(got) != 2 || got[0] != 2 || got[1] != 3 {
		t.Fatalf("unseen uids = %v", got)
	}
	subject, err := client.Search(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Subject", Value: "invoice"}}}, nil).Wait()
	if err != nil {
		t.Fatal(err)
	}
	if got := subject.AllSeqNums(); len(got) != 2 || got[0] != 1 || got[1] != 3 {
		t.Fatalf("subject seqs = %v", got)
	}
	body, err := client.Search(&imap.SearchCriteria{Body: []string{"lunch"}}, nil).Wait()
	if err != nil || len(body.AllSeqNums()) != 1 || body.AllSeqNums()[0] != 2 {
		t.Fatalf("body search = %v err=%v", body.AllSeqNums(), err)
	}
	flagged, _ := client.Search(&imap.SearchCriteria{Flag: []imap.Flag{imap.FlagFlagged}, Not: []imap.SearchCriteria{{Flag: []imap.Flag{imap.FlagSeen}}}}, nil).Wait()
	if got := flagged.AllSeqNums(); len(got) != 1 || got[0] != 3 {
		t.Fatalf("flagged-not-seen = %v", got)
	}
	since, _ := client.Search(&imap.SearchCriteria{SentSince: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}, nil).Wait()
	if len(since.AllSeqNums()) != 0 {
		t.Fatal("future SENTSINCE should match nothing")
	}
}

func (h *harness) countMessageQueries() *atomic.Int64 {
	var queries atomic.Int64
	counter := ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, q ent.Query) (ent.Value, error) {
			queries.Add(1)
			return next.Query(ctx, q)
		})
	})
	h.client.MailboxMessage.Intercept(counter)
	h.client.Message.Intercept(counter)
	return &queries
}

func TestSearchFromView(t *testing.T) {
	h := newHarness(t)
	h.deliver("INBOX", "one", mailstore.Flags{Seen: true, Answered: true})
	removed := h.deliver("INBOX", "two", mailstore.Flags{})
	third := h.deliver("INBOX", "three", mailstore.Flags{Flagged: true})
	h.deliver("INBOX", "four", mailstore.Flags{Deleted: true, Draft: true})
	if err := h.store.SoftDelete(context.Background(), removed); err != nil {
		t.Fatal(err)
	}
	queries := h.countMessageQueries()
	client := h.dial(nil)
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	options := &imap.SearchOptions{ReturnAll: true, ReturnCount: true, ReturnMin: true, ReturnMax: true}
	flagged := imap.SearchCriteria{Flag: []imap.Flag{imap.FlagFlagged}}
	deleted := imap.SearchCriteria{Flag: []imap.Flag{imap.FlagDeleted}}
	subject := imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Subject", Value: "one"}}}
	cases := []struct {
		name     string
		criteria imap.SearchCriteria
		seq, uid string
		needsDB  bool
	}{
		{"all", imap.SearchCriteria{}, "1:3", "1,3:4", false},
		{"uid range", imap.SearchCriteria{UID: []imap.UIDSet{{{Start: 2, Stop: 3}}}}, "2", "3", false},
		{"seq range", imap.SearchCriteria{SeqNum: []imap.SeqSet{{{Start: 2, Stop: 0}}}}, "2:3", "3:4", false},
		{"unseen", imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagSeen}}, "2:3", "3:4", false},
		{"not deleted", imap.SearchCriteria{Not: []imap.SearchCriteria{deleted}}, "1:2", "1,3", false},
		{"or flags", imap.SearchCriteria{Or: [][2]imap.SearchCriteria{{flagged, deleted}}}, "2:3", "3:4", false},
		{"no matches", imap.SearchCriteria{Flag: []imap.Flag{imap.FlagAnswered, imap.FlagDraft}}, "", "", false},
		{"mixed", imap.SearchCriteria{Or: [][2]imap.SearchCriteria{{flagged, subject}}}, "1:2", "1,3", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, uid := range []bool{false, true} {
				search, want := client.Search, tc.seq
				if uid {
					search, want = client.UIDSearch, tc.uid
				}
				queries.Store(0)
				got, err := search(&tc.criteria, options).Wait()
				if err != nil {
					t.Fatal(err)
				}
				if n := queries.Load(); (n > 0) != tc.needsDB {
					t.Fatalf("uid=%t: %d message queries, needsDB=%t", uid, n, tc.needsDB)
				}
				slow := tc.criteria
				slow.Larger = 1
				reference, err := search(&slow, options).Wait()
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, reference) {
					t.Fatalf("uid=%t: got %+v, slow path returned %+v", uid, got, reference)
				}
				var all string
				if got.All != nil {
					all = got.All.String()
				}
				if all != want {
					t.Fatalf("uid=%t: got %q, want %q", uid, all, want)
				}
			}
		})
	}
	if err := h.store.SoftDelete(context.Background(), third); err != nil {
		t.Fatal(err)
	}
	got, err := client.Search(&imap.SearchCriteria{}, options).Wait()
	if err != nil || !reflect.DeepEqual(got.AllSeqNums(), []uint32{1, 3}) {
		t.Fatalf("search with pending expunge = %+v err=%v", got, err)
	}
}

func TestSearchAllLargeMailbox(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	folder, err := h.store.FolderByName(ctx, h.mbox.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	const count, batchSize = 2500, 100
	var last *ent.MailboxMessage
	for start := 0; start < count; start += batchSize {
		var messages []*ent.MessageCreate
		var items []*ent.MailboxMessageCreate
		for i := range batchSize {
			id := ids.New().String()
			messages = append(messages, h.client.Message.Create().SetID(id).SetTraceID("t").SetBlobKey(id).SetSha256(id).SetSizeBytes(42))
			items = append(items, h.client.MailboxMessage.Create().SetMailboxID(h.mbox.ID).SetFolderID(folder.ID).
				SetMessageID(id).SetUID(uint32(start+i+1)).SetOriginalRcpt("alice@example.test").SetBaseRcpt("alice@example.test"))
		}
		if err := h.client.Message.CreateBulk(messages...).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		rows, err := h.client.MailboxMessage.CreateBulk(items...).Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		last = rows[len(rows)-1]
	}
	if err := h.client.Folder.UpdateOne(folder).SetUIDNext(count + 1).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var loaded atomic.Int64
	h.client.MailboxMessage.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, q ent.Query) (ent.Value, error) {
			value, err := next.Query(ctx, q)
			if rows, ok := value.([]*ent.MailboxMessage); ok {
				loaded.Add(int64(len(rows)))
			}
			return value, err
		})
	}))
	queries := h.countMessageQueries()
	client := h.dial(nil)
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	queries.Store(0)
	got, err := client.UIDSearch(&imap.SearchCriteria{}, &imap.SearchOptions{ReturnAll: true, ReturnCount: true, ReturnMin: true, ReturnMax: true}).Wait()
	if err != nil || got.Count != count || got.Min != 1 || got.Max != count || len(got.AllUIDs()) != count {
		t.Fatalf("search all = %+v err=%v", got, err)
	}
	if n := queries.Load(); n != 0 {
		t.Fatalf("UID SEARCH ALL made %d message queries after SELECT", n)
	}
	if _, err := h.store.SetFlags(ctx, last, mailstore.Flags{Seen: true}); err != nil {
		t.Fatal(err)
	}
	loaded.Store(0)
	changed, err := client.Fetch(imap.UIDSet{{Start: 1, Stop: 0}}, &imap.FetchOptions{Flags: true, ChangedSince: 1}).Collect()
	if err != nil || len(changed) != 1 || changed[0].UID != count || changed[0].ModSeq != 2 || loaded.Load() != 1 {
		t.Fatalf("changed=%+v membership rows loaded=%d err=%v", changed, loaded.Load(), err)
	}
}

func TestSortDateFallsBackToArrival(t *testing.T) {
	h := newHarness(t)
	first := h.deliver("INBOX", "one", mailstore.Flags{})
	missing := h.deliver("INBOX", "two", mailstore.Flags{Seen: true})
	early := h.deliver("INBOX", "three", mailstore.Flags{})
	ctx := context.Background()
	if err := h.client.Message.UpdateOneID(first.MessageID).SetDate(missing.CreatedAt).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.client.Message.UpdateOneID(missing.MessageID).ClearDate().Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.client.Message.UpdateOneID(early.MessageID).SetDate(missing.CreatedAt.Add(-time.Hour)).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	queries := h.countMessageQueries()
	client := h.dial(nil)
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if got := sortBy(t, client, imapclient.SortCriterion{Key: imapclient.SortKeyDate}); !reflect.DeepEqual(got, []uint32{3, 1, 2}) {
		t.Fatalf("date sort = %v", got)
	}
	if got := sortBy(t, client, imapclient.SortCriterion{Key: imapclient.SortKeyDate, Reverse: true}); !reflect.DeepEqual(got, []uint32{1, 2, 3}) {
		t.Fatalf("reverse date sort = %v", got)
	}
	queries.Store(0)
	got, err := client.UIDSort(&imapclient.SortOptions{
		SearchCriteria: &imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagSeen}},
		SortCriteria:   []imapclient.SortCriterion{{Key: imapclient.SortKeyDate}},
	}).Wait()
	if err != nil || !reflect.DeepEqual(got, []uint32{3, 1}) || queries.Load() != 1 {
		t.Fatalf("unseen date sort = %v queries=%d err=%v", got, queries.Load(), err)
	}
}

func TestIdleReceivesNewMailAndFlagChanges(t *testing.T) {
	h := newHarness(t)
	h.deliver("INBOX", "existing", mailstore.Flags{})
	exists := make(chan uint32, 4)
	flagged := make(chan uint32, 4)
	client := h.dial(&imapclient.UnilateralDataHandler{
		Mailbox: func(data *imapclient.UnilateralDataMailbox) {
			if data.NumMessages != nil {
				exists <- *data.NumMessages
			}
		},
		Fetch: func(msg *imapclient.FetchMessageData) {
			for {
				item := msg.Next()
				if item == nil {
					return
				}
				if _, ok := item.(imapclient.FetchItemDataFlags); ok {
					flagged <- msg.SeqNum
				}
			}
		},
	})
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	idle, err := client.Idle()
	if err != nil {
		t.Fatal(err)
	}
	item := h.deliver("INBOX", "arrived while idling", mailstore.Flags{})
	select {
	case n := <-exists:
		if n != 2 {
			t.Fatalf("EXISTS = %d, want 2", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no EXISTS during IDLE")
	}
	flags := mailstore.FlagsOf(item)
	flags.Seen = true
	if _, err := h.store.SetFlags(context.Background(), item, flags); err != nil {
		t.Fatal(err)
	}
	select {
	case seq := <-flagged:
		if seq != 2 {
			t.Fatalf("flag update seq = %d", seq)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no FETCH FLAGS during IDLE")
	}
	if err := idle.Close(); err != nil {
		t.Fatal(err)
	}
	if err := idle.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestFlagChangesSurviveCommandsWithoutWriter(t *testing.T) {
	h := newHarness(t)
	item := h.deliver("INBOX", "one", mailstore.Flags{})
	flagged := make(chan uint32, 4)
	client := h.dial(&imapclient.UnilateralDataHandler{
		Fetch: func(msg *imapclient.FetchMessageData) {
			for {
				next := msg.Next()
				if next == nil {
					return
				}
				if _, ok := next.(imapclient.FetchItemDataFlags); ok {
					flagged <- msg.SeqNum
				}
			}
		},
	})
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	flags := mailstore.FlagsOf(item)
	flags.Seen = true
	if _, err := h.store.SetFlags(context.Background(), item, flags); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Search(&imap.SearchCriteria{}, nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if err := client.Noop().Wait(); err != nil {
		t.Fatal(err)
	}
	select {
	case seq := <-flagged:
		if seq != 1 {
			t.Fatalf("flag update seq = %d", seq)
		}
	default:
		t.Fatal("flag change was never reported")
	}
}

func TestAppendMoveCopyAndLabels(t *testing.T) {
	h := newHarness(t)
	client := h.dial(nil)
	raw := testutil.RawMessage("appended")
	append := client.Append("Drafts", int64(len(raw)), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagSeen}})
	if _, err := append.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := append.Close(); err != nil {
		t.Fatal(err)
	}
	appended, err := append.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if appended.UID != 1 {
		t.Fatalf("append uid = %d", appended.UID)
	}
	if _, err := client.Select("Drafts", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	fetched, _ := client.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{Flags: true}).Collect()
	flags := fetched[0].Flags
	if !containsFlag(flags, imap.FlagSeen) || !containsFlag(flags, imap.FlagDraft) {
		t.Fatalf("draft flags = %v", flags)
	}
	if err := client.Create("Labels/Important", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	copied, err := client.Copy(imap.SeqSetNum(1), "Labels/Important").Wait()
	if err != nil {
		t.Fatal(err)
	}
	if copied.DestUIDs.String() != "1" {
		t.Fatalf("label copy dest uids = %s", copied.DestUIDs.String())
	}
	moved, err := client.Move(imap.SeqSetNum(1), "Archive").Wait()
	if err != nil {
		t.Fatal(err)
	}
	if moved.DestUIDs.String() != "1" {
		t.Fatalf("move dest uids = %v", moved.DestUIDs)
	}
	drafts, _ := client.Status("Drafts", &imap.StatusOptions{NumMessages: true}).Wait()
	if *drafts.NumMessages != 0 {
		t.Fatal("moved message still in Drafts")
	}
	if _, err := client.Select("Labels/Important", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	labelled, _ := client.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{UID: true, Envelope: true}).Collect()
	if len(labelled) != 1 || labelled[0].Envelope.Subject != "appended" {
		t.Fatalf("label view = %+v", labelled)
	}
	reloaded, _ := h.client.Mailbox.Get(context.Background(), h.mbox.ID)
	if reloaded.UsedBytes != int64(len(mailparse.NormalizeMessage(raw))) {
		t.Fatalf("used_bytes = %d, want %d", reloaded.UsedBytes, len(raw))
	}
	listed, err := client.List("", "*", &imap.ListOptions{ReturnStatus: &imap.StatusOptions{NumMessages: true}}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	names := map[string][]imap.MailboxAttr{}
	for _, item := range listed {
		names[item.Mailbox] = item.Attrs
	}
	if _, ok := names["Labels/Important"]; !ok || !containsAttr(names["Trash"], imap.MailboxAttrTrash) || !containsAttr(names["Labels"], imap.MailboxAttrNoSelect) {
		t.Fatalf("list = %v", names)
	}
}

func TestMoveIntoLabelArchivesMessage(t *testing.T) {
	h := newHarness(t)
	h.deliver("INBOX", "one", mailstore.Flags{})
	client := h.dial(nil)
	if err := client.Create("Labels/Work", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Move(imap.SeqSetNum(1), "Labels/Work").Wait(); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]uint32{"INBOX": 0, "Archive": 1, "Labels/Work": 1} {
		status, err := client.Status(name, &imap.StatusOptions{NumMessages: true}).Wait()
		if err != nil {
			t.Fatal(err)
		}
		if *status.NumMessages != want {
			t.Fatalf("%s has %d messages, want %d", name, *status.NumMessages, want)
		}
	}
}

func TestAppendDedupesOnlyIdenticalBytes(t *testing.T) {
	h := newHarness(t)
	client := h.dial(nil)
	raw := testutil.RawMessage("draft")
	edited := []byte(strings.Replace(string(raw), "body of", "edited body of", 1))
	var uids []imap.UID
	for _, body := range [][]byte{raw, edited, edited} {
		cmd := client.Append("Drafts", int64(len(body)), nil)
		if _, err := cmd.Write(body); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Close(); err != nil {
			t.Fatal(err)
		}
		data, err := cmd.Wait()
		if err != nil {
			t.Fatal(err)
		}
		uids = append(uids, data.UID)
	}
	if uids[0] == uids[1] || uids[1] != uids[2] {
		t.Fatalf("append uids = %v", uids)
	}
}

func TestAppendToSentReplacesSubmittedCopyWithSameMessageID(t *testing.T) {
	h := newHarness(t)
	submitted := testutil.RawMessage("sent")
	other := testutil.RawMessage("other")
	h.deliverRaw("Sent", submitted)
	h.deliverRaw("Sent", other)
	client := h.dial(nil)
	clientCopy := []byte(strings.Replace(string(submitted), "To: rcpt@example.com\r\n", "To: rcpt@example.com\r\nBcc: hidden@example.com\r\n", 1))
	cmd := client.Append("Sent", int64(len(clientCopy)), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagSeen}})
	if _, err := cmd.Write(clientCopy); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Close(); err != nil {
		t.Fatal(err)
	}
	appended, err := cmd.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Select("Sent", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	fetched, err := client.Fetch(imap.SeqSetNum(1, 2), &imap.FetchOptions{UID: true, Envelope: true}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if len(fetched) != 2 {
		t.Fatalf("sent has %d messages, want 2", len(fetched))
	}
	replaced := fetched[1]
	if replaced.UID != appended.UID || replaced.Envelope.Subject != "sent" || len(replaced.Envelope.Bcc) != 1 {
		t.Fatalf("sent view = %+v, %+v", fetched[0].Envelope, replaced.Envelope)
	}
	reloaded, err := h.client.Mailbox.Get(context.Background(), h.mbox.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(len(other) + len(mailparse.NormalizeMessage(clientCopy))); reloaded.UsedBytes != want {
		t.Fatalf("used_bytes = %d, want %d", reloaded.UsedBytes, want)
	}
}

func TestMoveResolvesSeqNumsBeforeExpunge(t *testing.T) {
	h := newHarness(t)
	first := h.deliver("INBOX", "one", mailstore.Flags{})
	h.deliver("INBOX", "two", mailstore.Flags{})
	h.deliver("INBOX", "three", mailstore.Flags{})
	client := h.dial(nil)
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SoftDelete(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	moved, err := client.Move(imap.SeqSetNum(2), "Archive").Wait()
	if err != nil {
		t.Fatal(err)
	}
	if moved.SourceUIDs.String() != "2" {
		t.Fatalf("moved source uids = %s, want 2", moved.SourceUIDs.String())
	}
}

func TestEmptyUIDCopySucceeds(t *testing.T) {
	h := newHarness(t)
	h.deliver("INBOX", "one", mailstore.Flags{})
	client := h.dial(nil)
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	var uids imap.UIDSet
	uids.AddNum(99)
	if _, err := client.Copy(uids, "Archive").Wait(); err != nil {
		t.Fatal(err)
	}
	if err := client.Noop().Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestCloseAfterExamine(t *testing.T) {
	h := newHarness(t)
	h.deliver("INBOX", "one", mailstore.Flags{Deleted: true})
	client := h.dial(nil)
	if _, err := client.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		t.Fatal(err)
	}
	if err := client.UnselectAndExpunge().Wait(); err != nil {
		t.Fatal(err)
	}
	inbox, _ := client.Status("INBOX", &imap.StatusOptions{NumMessages: true}).Wait()
	if *inbox.NumMessages != 1 {
		t.Fatal("close after examine expunged messages")
	}
}

func TestStoreAddKeepsConcurrentFlags(t *testing.T) {
	h := newHarness(t)
	item := h.deliver("INBOX", "one", mailstore.Flags{})
	client := h.dial(nil)
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SetFlags(context.Background(), item, mailstore.Flags{Flagged: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Store(imap.SeqSetNum(1), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagSeen}}, nil).Collect(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := h.client.MailboxMessage.Get(context.Background(), item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.Read || !reloaded.Flagged {
		t.Fatalf("flags after +FLAGS = %+v", mailstore.FlagsOf(reloaded))
	}
}

func TestRevokedPasswordEndsSession(t *testing.T) {
	h := newHarness(t)
	client := h.dial(nil)
	if err := client.Noop().Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.AppPassword.Update().SetRevokedAt(time.Now()).Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := client.Noop().Wait(); err == nil {
		t.Fatal("noop after revocation should fail")
	}
}

func TestStatusCountsFolderAndLabel(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	seen := h.deliver("INBOX", "seen", mailstore.Flags{Seen: true})
	unseen := h.deliver("INBOX", "unseen", mailstore.Flags{})
	h.deliver("INBOX", "seen deleted", mailstore.Flags{Seen: true, Deleted: true})
	gone := h.deliver("INBOX", "soft deleted", mailstore.Flags{})
	if err := h.store.SoftDeleteMany(ctx, []*ent.MailboxMessage{gone}); err != nil {
		t.Fatal(err)
	}
	var wantSize int64
	for _, item := range []*ent.MailboxMessage{seen, unseen} {
		msg, err := h.client.Message.Get(ctx, item.MessageID)
		if err != nil {
			t.Fatal(err)
		}
		wantSize += msg.SizeBytes
	}
	client := h.dial(nil)
	all := &imap.StatusOptions{NumMessages: true, NumUnseen: true, NumDeleted: true, Size: true}
	inbox, err := client.Status("INBOX", all).Wait()
	if err != nil {
		t.Fatal(err)
	}
	if *inbox.NumMessages != 3 || *inbox.NumUnseen != 1 || *inbox.NumDeleted != 1 {
		t.Fatalf("inbox status = messages %d unseen %d deleted %d", *inbox.NumMessages, *inbox.NumUnseen, *inbox.NumDeleted)
	}
	if *inbox.Size <= wantSize {
		t.Fatalf("inbox size = %d, want > %d", *inbox.Size, wantSize)
	}
	if err := client.Create("Labels/Work", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Copy(imap.SeqSetNum(1, 2), "Labels/Work").Wait(); err != nil {
		t.Fatal(err)
	}
	work, err := client.Status("Labels/Work", all).Wait()
	if err != nil {
		t.Fatal(err)
	}
	if *work.NumMessages != 2 || *work.NumUnseen != 1 || *work.NumDeleted != 0 || *work.Size != wantSize {
		t.Fatalf("label status = messages %d unseen %d deleted %d size %d (want size %d)", *work.NumMessages, *work.NumUnseen, *work.NumDeleted, *work.Size, wantSize)
	}
	empty, err := client.Status("Trash", all).Wait()
	if err != nil {
		t.Fatal(err)
	}
	if *empty.NumMessages != 0 || *empty.Size != 0 {
		t.Fatalf("trash status = %+v", empty)
	}
}

func TestQuotaRejectsAppend(t *testing.T) {
	h := newHarness(t)
	if _, err := h.client.Mailbox.UpdateOneID(h.mbox.ID).SetQuotaBytes(10).Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	client := h.dial(nil)
	raw := testutil.RawMessage("too big")
	append := client.Append("INBOX", int64(len(raw)), nil)
	_, _ = append.Write(raw)
	_ = append.Close()
	if _, err := append.Wait(); err == nil || !strings.Contains(strings.ToUpper(err.Error()), "QUOTA") {
		t.Fatalf("expected OVERQUOTA, got %v", err)
	}
}

func containsFlag(flags []imap.Flag, want imap.Flag) bool {
	for _, flag := range flags {
		if flag == want {
			return true
		}
	}
	return false
}

func containsAttr(attrs []imap.MailboxAttr, want imap.MailboxAttr) bool {
	for _, attr := range attrs {
		if attr == want {
			return true
		}
	}
	return false
}

func (h *harness) wireAnonymous() *wireSession {
	h.t.Helper()
	conn, err := net.DialTimeout("tcp", h.addr, 5*time.Second)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { conn.Close() })
	w := &wireSession{h.t, conn, bufio.NewReader(conn)}
	w.line()
	return w
}

func TestIDBeforeLogin(t *testing.T) {
	h := newHarness(t)
	w := h.wireAnonymous()
	w.command("CAPABILITY", " ID", "a OK")
	w.command(`ID ("name" "iPhone Mail" "version" "20B110" "os" "iOS" "os-version" NIL)`, `* ID ("name" "haitatsu")`, "a OK")
	w.command("ID NIL", `* ID ("name" "haitatsu")`, "a OK")
	w.command(`ID ("name")`, "a BAD")
	w.command("LOGIN alice@example.test "+testPassword, "a OK")
	w.command("ID NIL", "* ID", "a OK")
}

func TestSelectReportsModSeqForEmptyAndUntrackedFolders(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	w := h.wire()
	w.command("CREATE Empty", "a OK")
	w.command("ENABLE CONDSTORE", "a OK")
	w.command("SELECT Empty", "[HIGHESTMODSEQ 1]", "a OK")
	empty, err := h.store.FolderByName(ctx, h.mbox.ID, "Empty")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.client.Folder.UpdateOne(empty).SetHighestModSeq(0).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	reply := w.command("SELECT Empty", "[NOMODSEQ]", "a OK")
	if strings.Contains(reply, "HIGHESTMODSEQ") {
		t.Fatalf("untracked folder reported a mod-sequence: %s", reply)
	}
}

func TestListExtended(t *testing.T) {
	h := newHarness(t)
	w := h.wire()
	w.command("CAPABILITY", "LIST-EXTENDED", "a OK")
	w.command("CREATE Labels/Work", "a OK")
	reply := w.command(`LIST (SUBSCRIBED) "" "*"`, `\Subscribed) "/" INBOX`, `"/" "Labels/Work"`, "a OK")
	if strings.Contains(reply, `"/" "Labels"\r\n`) {
		t.Fatalf("unsubscribed label root listed: %s", reply)
	}
	reply = w.command(`LIST (SPECIAL-USE) "" "*"`, `\Sent`, `\Trash`, "a OK")
	if strings.Contains(reply, "INBOX") || strings.Contains(reply, "Work") {
		t.Fatalf("non special-use mailbox listed: %s", reply)
	}
	w.command(`LIST (SUBSCRIBED RECURSIVEMATCH) "" "%"`, `"/" "Labels" (CHILDINFO ("SUBSCRIBED"))`, "a OK")
	reply = w.command(`LSUB "" "%"`, `* LSUB (\Noselect \HasChildren) "/" "Labels"`, "* LSUB (\\HasNoChildren) \"/\" INBOX", "a OK")
	if strings.Contains(reply, `\Subscribed`) || strings.Contains(reply, "CHILDINFO") {
		t.Fatalf("LSUB leaked LIST-EXTENDED data: %s", reply)
	}
	reply = w.command(`LIST "" "*" RETURN (SUBSCRIBED CHILDREN SPECIAL-USE)`, `(\Sent \HasNoChildren \Subscribed)`, `(\Noselect \HasChildren) "/" "Labels"`, "a OK")
	if strings.Contains(reply, `\HasChildren \Subscribed) "/" "Labels"`) {
		t.Fatalf("label root marked subscribed: %s", reply)
	}
	w.command(`LIST "" ("INBOX" "Sent") RETURN (STATUS (MESSAGES))`, `"/" INBOX`, `"/" "Sent"`, "* STATUS INBOX (MESSAGES 0)", "a OK")
	w.command(`LIST (RECURSIVEMATCH) "" "*"`, "a BAD")
}
