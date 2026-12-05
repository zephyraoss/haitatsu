package imapserver_test

import (
	"bufio"
	"bytes"
	"context"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	goimapserver "github.com/emersion/go-imap/v2/imapserver"

	"github.com/zephyraoss/haitatsu/internal/database/ent"
	"github.com/zephyraoss/haitatsu/internal/mailstore"
)

type testMessage struct {
	id      string
	from    string
	subject string
	date    string
	headers string
	body    string
}

func (m testMessage) raw() []byte {
	var b strings.Builder
	b.WriteString("From: " + m.from + "\r\n")
	b.WriteString("To: alice@example.test\r\n")
	b.WriteString("Subject: " + m.subject + "\r\n")
	b.WriteString("Message-ID: <" + m.id + ">\r\n")
	b.WriteString("Date: " + m.date + "\r\n")
	b.WriteString(m.headers)
	b.WriteString("\r\n")
	b.WriteString(m.body + "\r\n")
	return []byte(b.String())
}

func appendMessages(t *testing.T, client *imapclient.Client, messages ...testMessage) {
	t.Helper()
	arrival := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, msg := range messages {
		raw := msg.raw()
		cmd := client.Append("INBOX", int64(len(raw)), &imap.AppendOptions{Time: arrival.Add(time.Duration(i) * time.Hour)})
		if _, err := cmd.Write(raw); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
}

func sortBy(t *testing.T, client *imapclient.Client, criteria ...imapclient.SortCriterion) []uint32 {
	t.Helper()
	nums, err := client.Sort(&imapclient.SortOptions{SearchCriteria: &imap.SearchCriteria{}, SortCriteria: criteria}).Wait()
	if err != nil {
		t.Fatal(err)
	}
	return nums
}

func TestSortOrdersByRequestedKeys(t *testing.T) {
	h := newHarness(t)
	client := h.dial(nil)
	appendMessages(t, client,
		testMessage{id: "1@x", from: "Zed <zed@example.test>", subject: "Re: banana", date: "Mon, 03 Jan 2022 10:00:00 +0000", body: "short"},
		testMessage{id: "2@x", from: "amy@example.test", subject: "apple", date: "Sat, 01 Jan 2022 10:00:00 +0000", body: strings.Repeat("long ", 100)},
		testMessage{id: "3@x", from: "Bob <BOB@example.test>", subject: "[list] Cherry (fwd)", date: "Sun, 02 Jan 2022 10:00:00 +0000", body: "medium body"},
	)
	cases := []struct {
		name     string
		criteria []imapclient.SortCriterion
		want     []uint32
	}{
		{"subject", []imapclient.SortCriterion{{Key: imapclient.SortKeySubject}}, []uint32{2, 1, 3}},
		{"reverse date", []imapclient.SortCriterion{{Key: imapclient.SortKeyDate, Reverse: true}}, []uint32{1, 3, 2}},
		{"from", []imapclient.SortCriterion{{Key: imapclient.SortKeyFrom}}, []uint32{2, 3, 1}},
		{"size", []imapclient.SortCriterion{{Key: imapclient.SortKeySize}}, []uint32{1, 3, 2}},
		{"reverse arrival", []imapclient.SortCriterion{{Key: imapclient.SortKeyArrival, Reverse: true}}, []uint32{3, 2, 1}},
		{"ties keep mailbox order", []imapclient.SortCriterion{{Key: imapclient.SortKeyTo}}, []uint32{1, 2, 3}},
		{"secondary key", []imapclient.SortCriterion{{Key: imapclient.SortKeyTo}, {Key: imapclient.SortKeyDate}}, []uint32{2, 3, 1}},
	}
	for _, tc := range cases {
		if got := sortBy(t, client, tc.criteria...); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	uids, err := client.UIDSort(&imapclient.SortOptions{
		SearchCriteria: &imap.SearchCriteria{Not: []imap.SearchCriteria{{Header: []imap.SearchCriteriaHeaderField{{Key: "Subject", Value: "apple"}}}}},
		SortCriteria:   []imapclient.SortCriterion{{Key: imapclient.SortKeyDate}},
	}).Wait()
	if err != nil || !reflect.DeepEqual(uids, []uint32{3, 1}) {
		t.Fatalf("uid sort = %v err=%v", uids, err)
	}
}

var threadFixture = []testMessage{
	{id: "a@x", from: "a@example.test", subject: "topic", date: "Mon, 03 Jan 2022 10:00:00 +0000"},
	{id: "b@x", from: "b@example.test", subject: "Re: topic", date: "Mon, 03 Jan 2022 11:00:00 +0000", headers: "In-Reply-To: <a@x>\r\n"},
	{id: "c@x", from: "c@example.test", subject: "Re: topic", date: "Mon, 03 Jan 2022 12:00:00 +0000", headers: "References: <a@x> <b@x>\r\n"},
	{id: "d@x", from: "d@example.test", subject: "Re: topic", date: "Mon, 03 Jan 2022 13:00:00 +0000", headers: "References: <a@x>\r\n"},
	{id: "e@x", from: "e@example.test", subject: "other", date: "Tue, 04 Jan 2022 10:00:00 +0000"},
	{id: "f@x", from: "f@example.test", subject: "Re: lost", date: "Wed, 05 Jan 2022 10:00:00 +0000", headers: "References: <missing@x>\r\n"},
	{id: "g@x", from: "g@example.test", subject: "Re: lost", date: "Wed, 05 Jan 2022 11:00:00 +0000", headers: "References: <missing@x>\r\n"},
	{id: "h@x", from: "h@example.test", subject: "Re: other", date: "Tue, 04 Jan 2022 12:00:00 +0000"},
}

func threads(t *testing.T, client *imapclient.Client, algorithm imap.ThreadAlgorithm) []imapclient.ThreadData {
	t.Helper()
	data, err := client.Thread(&imapclient.ThreadOptions{Algorithm: algorithm, SearchCriteria: &imap.SearchCriteria{}}).Wait()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestThreadReferences(t *testing.T) {
	h := newHarness(t)
	client := h.dial(nil)
	appendMessages(t, client, threadFixture...)
	want := []imapclient.ThreadData{
		{Chain: []uint32{1}, SubThreads: []imapclient.ThreadData{{Chain: []uint32{2, 3}}, {Chain: []uint32{4}}}},
		{Chain: []uint32{5, 8}},
		{SubThreads: []imapclient.ThreadData{{Chain: []uint32{6}}, {Chain: []uint32{7}}}},
	}
	if got := threads(t, client, imap.ThreadReferences); !reflect.DeepEqual(got, want) {
		t.Fatalf("threads = %+v, want %+v", got, want)
	}
}

func TestThreadOrderedSubject(t *testing.T) {
	h := newHarness(t)
	client := h.dial(nil)
	appendMessages(t, client, threadFixture...)
	want := []imapclient.ThreadData{
		{Chain: []uint32{1}, SubThreads: []imapclient.ThreadData{{Chain: []uint32{2}}, {Chain: []uint32{3}}, {Chain: []uint32{4}}}},
		{Chain: []uint32{5, 8}},
		{Chain: []uint32{6, 7}},
	}
	if got := threads(t, client, imap.ThreadOrderedSubject); !reflect.DeepEqual(got, want) {
		t.Fatalf("threads = %+v, want %+v", got, want)
	}
}

func TestThreadReferencesBackfillsLegacyMessages(t *testing.T) {
	h := newHarness(t)
	parent := h.deliver("INBOX", "parent", mailstore.Flags{})
	reply := h.deliverRaw("INBOX", []byte("From: x@example.test\r\nSubject: unrelated\r\nMessage-ID: <reply@x>\r\nIn-Reply-To: <parent@example.com>\r\nDate: Tue, 02 Sep 2025 10:00:00 +0000\r\n\r\nhi\r\n"))
	client := h.dial(nil)
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	want := []imapclient.ThreadData{{Chain: []uint32{1, 2}}}
	if got := threads(t, client, imap.ThreadReferences); !reflect.DeepEqual(got, want) {
		t.Fatalf("threads = %+v, want %+v", got, want)
	}
	for _, item := range []*ent.MailboxMessage{parent, reply} {
		msg, err := h.client.Message.Get(context.Background(), item.MessageID)
		if err != nil {
			t.Fatal(err)
		}
		if msg.ReferenceIds == nil {
			t.Fatalf("reference ids were not backfilled for %s", msg.ID)
		}
	}
}

func TestHeaderSectionsComeFromStoredHeaderBlock(t *testing.T) {
	h := newHarness(t)
	client := h.dial(nil)
	message := testMessage{
		id:      "hdr@x",
		from:    "Zed <zed@example.test>",
		subject: "header order",
		date:    "Mon, 03 Jan 2022 10:00:00 +0000",
		headers: "X-Long: first part\r\n  folded continuation\r\nDKIM-Signature: v=1; a=rsa-sha256;\r\n\tb=abc\r\nCC: carol@example.test\r\n",
		body:    "body text",
	}
	appendMessages(t, client, message)
	sections := []*imap.FetchItemBodySection{
		{Specifier: imap.PartSpecifierHeader, Peek: true},
		{Specifier: imap.PartSpecifierHeader, HeaderFields: []string{"Subject", "X-Long", "From"}, Peek: true},
		{Specifier: imap.PartSpecifierHeader, HeaderFieldsNot: []string{"DKIM-Signature"}, Peek: true},
		{Specifier: imap.PartSpecifierHeader, Partial: &imap.SectionPartial{Offset: 5, Size: 40}, Peek: true},
	}
	before := h.blobs.Gets
	msgs, err := client.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{BodySection: sections, Envelope: true}).Collect()
	if err != nil || len(msgs) != 1 {
		t.Fatalf("fetch = %+v err=%v", msgs, err)
	}
	if h.blobs.Gets != before {
		t.Fatalf("header fetch hit blob store %d times", h.blobs.Gets-before)
	}
	for i, section := range sections {
		want := goimapserver.ExtractBodySection(bytes.NewReader(message.raw()), section)
		if got := msgs[0].FindBodySection(section); !bytes.Equal(got, want) {
			t.Errorf("section %d = %q, want %q", i, got, want)
		}
	}
	if msgs[0].Envelope.Subject != "header order" || len(msgs[0].Envelope.Cc) != 1 {
		t.Fatalf("envelope = %+v", msgs[0].Envelope)
	}
}

func TestHeaderFetchBackfillsLegacyMessagesAndMarksSeen(t *testing.T) {
	h := newHarness(t)
	item := h.deliver("INBOX", "legacy", mailstore.Flags{})
	client := h.dial(nil)
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	section := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, HeaderFields: []string{"Subject"}}
	before := h.blobs.Gets
	msgs, err := client.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil || len(msgs) != 1 || h.blobs.Gets != before+1 {
		t.Fatalf("legacy header fetch should read the blob once: gets=%d err=%v", h.blobs.Gets-before, err)
	}
	if got := string(msgs[0].FindBodySection(section)); got != "Subject: legacy\r\n\r\n" {
		t.Fatalf("section = %q", got)
	}
	if !hasFlag(msgs[0].Flags, imap.FlagSeen) {
		t.Fatalf("non-peek header fetch should set \\Seen, flags = %v", msgs[0].Flags)
	}
	msg, err := h.client.Message.Get(context.Background(), item.MessageID)
	if err != nil || msg.HeaderBlock == nil {
		t.Fatalf("header block was not backfilled: err=%v", err)
	}
	if _, err := client.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{section}}).Collect(); err != nil || h.blobs.Gets != before+1 {
		t.Fatalf("backfilled header fetch should not read the blob: gets=%d err=%v", h.blobs.Gets-before, err)
	}
}

func hasFlag(flags []imap.Flag, want imap.Flag) bool {
	for _, flag := range flags {
		if flag == want {
			return true
		}
	}
	return false
}

func TestSortAndThreadRejectMalformedCommands(t *testing.T) {
	h := newHarness(t)
	conn, err := net.Dial("tcp", h.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	reader := bufio.NewReader(conn)
	send := func(tag, command string) string {
		t.Helper()
		if _, err := conn.Write([]byte(tag + " " + command + "\r\n")); err != nil {
			t.Fatal(err)
		}
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(line, tag+" ") {
				return strings.TrimSpace(strings.TrimPrefix(line, tag+" "))
			}
		}
	}
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	send("a", "LOGIN alice@example.test "+testPassword)
	send("b", "SELECT INBOX")
	cases := map[string]string{
		"SORT (REVERSE) UTF-8 ALL":          "BAD",
		"SORT (WEIGHT) UTF-8 ALL":           "BAD",
		"SORT (DATE) KOI8-R ALL":            "NO [BADCHARSET]",
		"THREAD SIDEWAYS UTF-8 ALL":         "BAD",
		"UID SORT (REVERSE DATE) UTF-8 ALL": "OK",
		"THREAD REFERENCES US-ASCII ALL":    "OK",
	}
	i := 0
	for command, want := range cases {
		i++
		if got := send("c"+strconv.Itoa(i), command); !strings.HasPrefix(got, want) {
			t.Errorf("%s: got %q, want prefix %q", command, got, want)
		}
	}
}
