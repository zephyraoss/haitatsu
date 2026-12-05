package outbound

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net/mail"
	"net/textproto"
	"slices"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/emersion/go-msgauth/dkim"

	"github.com/zephyraoss/haitatsu/internal/database/ent"
	"github.com/zephyraoss/haitatsu/internal/database/ent/dkimkey"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailbox"
	"github.com/zephyraoss/haitatsu/internal/database/ent/outboundjob"
	"github.com/zephyraoss/haitatsu/internal/database/ent/predicate"
	"github.com/zephyraoss/haitatsu/internal/database/ent/route"
	"github.com/zephyraoss/haitatsu/internal/ids"
	"github.com/zephyraoss/haitatsu/internal/mailparse"
	"github.com/zephyraoss/haitatsu/internal/mailstore"
	"github.com/zephyraoss/haitatsu/internal/routing"
	"github.com/zephyraoss/haitatsu/internal/spam"
)

var ErrDKIMKeyNotFound = errors.New("dkim key not found")
var ErrSenderNotAllowed = errors.New("sender not allowed")
var ErrRateLimited = errors.New("outbound rate limit exceeded")
var ErrTooManyRecipients = errors.New("too many recipients")
var ErrInvalidHeader = errors.New("invalid header field name")
var ErrOverQuota = mailstore.ErrOverQuota
var ErrRecipientOverQuota = errors.New("recipient mailbox over quota")

type BlobStore interface {
	PutMessage(ctx context.Context, key string, data []byte) error
}

type LocalRouter interface {
	Resolve(ctx context.Context, recipient string) (routing.Result, bool, error)
}

type LocalDeliverer interface {
	Deliver(ctx context.Context, raw []byte, recipients []routing.Result, assessment spam.Assessment) (*ent.Message, error)
}

type Limits struct {
	PerHour              int64
	PerDay               int64
	RecipientsPerMessage int64
}

type Submission struct {
	client         *ent.Client
	blobs          BlobStore
	store          *mailstore.Store
	publicHostname string
	instanceName   string
	defaults       func() Limits
	domainDefaults func() Limits
	router         LocalRouter
	local          LocalDeliverer
}

func NewSubmission(client *ent.Client, blobs BlobStore, store *mailstore.Store, publicHostname string, instanceName string, defaults func() Limits) *Submission {
	if defaults == nil {
		defaults = func() Limits { return Limits{} }
	}
	return &Submission{client: client, blobs: blobs, store: store, publicHostname: publicHostname, instanceName: instanceName, defaults: defaults, domainDefaults: defaults}
}

func (s *Submission) WithDomainLimits(limits func() Limits) *Submission {
	s.domainDefaults = limits
	return s
}

func (s *Submission) WithLocalDelivery(router LocalRouter, deliverer LocalDeliverer) *Submission {
	s.router = router
	s.local = deliverer
	return s
}

func (s *Submission) SenderAllowed(ctx context.Context, mbox *ent.Mailbox, address string) (bool, error) {
	address = strings.ToLower(strings.TrimSpace(address))
	if strings.EqualFold(address, mbox.PrimaryAddress) {
		return true, nil
	}
	routes, err := s.client.Route.Query().Where(route.SourceAddressEqualFold(address), route.StatusEQ("active"), route.DeletedAtIsNil()).All(ctx)
	if err != nil {
		return false, err
	}
	for _, item := range routes {
		for _, destination := range item.Destinations {
			if destination == mbox.ID {
				return true, nil
			}
		}
	}
	return false, nil
}

func (s *Submission) Submit(ctx context.Context, mailboxID string, from string, raw []byte, recipients []string) (*ent.Message, error) {
	sender, err := mail.ParseAddress(from)
	if err != nil {
		return nil, err
	}
	mbox, err := s.client.Mailbox.Query().Where(mailbox.IDEQ(mailboxID), mailbox.StatusEQ("active"), mailbox.DeletedAtIsNil()).Only(ctx)
	if err != nil {
		return nil, err
	}
	allowed, err := s.SenderAllowed(ctx, mbox, sender.Address)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, ErrSenderNotAllowed
	}
	scope := s.mailboxScope(mbox)
	fromAllowed := func(address string) (bool, error) { return s.SenderAllowed(ctx, mbox, address) }
	prepared, err := s.prepare(ctx, sender.Address, fromAllowed, raw, recipients, func(count int, size int64) error {
		if err := s.enforceLimits(ctx, s.client, scope, count); err != nil {
			return err
		}
		if mailstore.OverQuotaWith(mbox, size) {
			return ErrOverQuota
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := s.deliverLocally(ctx, prepared, "smtp.auth="+mbox.PrimaryAddress, mbox.ID); err != nil {
		return nil, err
	}
	sent, err := s.store.FolderByName(ctx, mailboxID, "Sent")
	if err != nil {
		return nil, err
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	msg, attach, item, err := s.enqueueInTx(ctx, tx, mbox, sent.ID, prepared)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.store.NotifyAttached(ctx, attach, item)
	return msg, nil
}

func (s *Submission) SubmitForDomain(ctx context.Context, domain string, from string, raw []byte, recipients []string) (*ent.Message, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	sender, err := mail.ParseAddress(from)
	if err != nil {
		return nil, err
	}
	if !inDomain(sender.Address, domain) {
		return nil, ErrSenderNotAllowed
	}
	fromAllowed := func(address string) (bool, error) { return inDomain(address, domain), nil }
	scope := s.domainScope(domain)
	prepared, err := s.prepare(ctx, sender.Address, fromAllowed, raw, recipients, func(count int, _ int64) error {
		return s.enforceLimits(ctx, s.client, scope, count)
	})
	if err != nil {
		return nil, err
	}
	if err := s.deliverLocally(ctx, prepared, "smtp.mailfrom="+sender.Address, domain); err != nil {
		return nil, err
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	msg, err := s.enqueueDomainInTx(ctx, tx, scope, prepared)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return msg, nil
}

func inDomain(address string, domain string) bool {
	return domain != "" && addressDomain(address) == domain
}

type preparedMessage struct {
	id         string
	traceID    string
	domain     string
	objectKey  string
	signed     []byte
	recipients []string
	local      []routing.Result
	relay      []string
}

func (s *Submission) prepare(ctx context.Context, sender string, fromAllowed senderCheck, raw []byte, recipients []string, admit func(recipientCount int, size int64) error) (preparedMessage, error) {
	domain := addressDomain(sender)
	key, err := s.client.DKIMKey.Query().Where(dkimkey.DomainEQ(domain)).Order(dkimkey.ByCreatedAt(entsql.OrderDesc()), dkimkey.ByID(entsql.OrderDesc())).First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return preparedMessage{}, ErrDKIMKeyNotFound
		}
		return preparedMessage{}, err
	}
	prepared := preparedMessage{id: ids.New().String(), traceID: ids.New().String(), domain: domain}
	if len(recipients) > 0 {
		prepared.recipients = dedupeAddresses(recipients)
	} else {
		prepared.recipients = outboundRecipients(nil, mailparse.Parse(mailparse.NormalizeMessage(raw)))
	}
	normalized, err := normalizeSubmittedMessage(raw, sender, fromAllowed, prepared.id, s.publicHostname, prepared.traceID, s.instanceName)
	if err != nil {
		return preparedMessage{}, err
	}
	if err := admit(len(prepared.recipients), int64(len(normalized))); err != nil {
		return preparedMessage{}, err
	}
	prepared.signed, err = signMessage(normalized, key)
	if err != nil {
		return preparedMessage{}, err
	}
	prepared.local, prepared.relay, err = s.splitRecipients(ctx, prepared.recipients, int64(len(prepared.signed)))
	if err != nil {
		return preparedMessage{}, err
	}
	prepared.objectKey = messageObjectKey(time.Now().UTC(), prepared.id)
	if err := s.blobs.PutMessage(ctx, prepared.objectKey, prepared.signed); err != nil {
		return preparedMessage{}, err
	}
	return prepared, nil
}

// enqueueInTx re-checks the send limits and quota under a mailbox row lock so
// that concurrent submissions for the same mailbox cannot all pass the checks
// before any of them records its job.
func (s *Submission) enqueueInTx(ctx context.Context, tx *ent.Tx, mbox *ent.Mailbox, sentFolderID string, prepared preparedMessage) (*ent.Message, mailstore.Attach, *ent.MailboxMessage, error) {
	client := tx.Client()
	if err := mailstore.LockMailbox(ctx, tx, mbox.ID); err != nil {
		return nil, mailstore.Attach{}, nil, err
	}
	if err := s.enforceLimits(ctx, client, s.mailboxScope(mbox), len(prepared.recipients)); err != nil {
		return nil, mailstore.Attach{}, nil, err
	}
	msg, err := createMessage(ctx, client, prepared.id, prepared.traceID, prepared.objectKey, prepared.signed, mailparse.Parse(prepared.signed))
	if err != nil {
		return nil, mailstore.Attach{}, nil, err
	}
	attach := mailstore.Attach{MailboxID: mbox.ID, MessageID: msg.ID, FolderID: sentFolderID, SizeBytes: int64(len(prepared.signed)), Flags: mailstore.Flags{Seen: true}, EnforceQuota: true}
	item, err := s.store.AttachInTx(ctx, tx, attach)
	if err != nil {
		return nil, mailstore.Attach{}, nil, err
	}
	if len(prepared.relay) == 0 {
		return msg, attach, item, nil
	}
	if _, err := client.OutboundJob.Create().SetMailboxID(mbox.ID).SetMessageID(msg.ID).SetReturnPath(ReturnPath(msg.ID, prepared.domain)).SetRecipients(prepared.relay).Save(ctx); err != nil {
		return nil, mailstore.Attach{}, nil, err
	}
	return msg, attach, item, nil
}

func (s *Submission) enqueueDomainInTx(ctx context.Context, tx *ent.Tx, scope sendScope, prepared preparedMessage) (*ent.Message, error) {
	client := tx.Client()
	if err := lockSenderDomain(ctx, client, prepared.domain); err != nil {
		return nil, err
	}
	if err := s.enforceLimits(ctx, client, scope, len(prepared.recipients)); err != nil {
		return nil, err
	}
	msg, err := createMessage(ctx, client, prepared.id, prepared.traceID, prepared.objectKey, prepared.signed, mailparse.Parse(prepared.signed))
	if err != nil {
		return nil, err
	}
	if len(prepared.relay) == 0 {
		return msg, nil
	}
	if _, err := client.OutboundJob.Create().SetMailboxID("").SetSenderDomain(prepared.domain).SetMessageID(msg.ID).SetReturnPath(ReturnPath(msg.ID, prepared.domain)).SetRecipients(prepared.relay).Save(ctx); err != nil {
		return nil, err
	}
	return msg, nil
}

func (s *Submission) splitRecipients(ctx context.Context, recipients []string, size int64) ([]routing.Result, []string, error) {
	if s.router == nil || s.local == nil {
		return nil, recipients, nil
	}
	var local []routing.Result
	var relay []string
	for _, recipient := range recipients {
		result, ok, err := s.router.Resolve(ctx, recipient)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			relay = append(relay, recipient)
			continue
		}
		result.Mailboxes = slices.DeleteFunc(result.Mailboxes, func(mbox *ent.Mailbox) bool {
			return mailstore.OverQuotaWith(mbox, size)
		})
		if len(result.Mailboxes) == 0 {
			return nil, nil, ErrRecipientOverQuota
		}
		local = append(local, result)
	}
	return local, relay, nil
}

func (s *Submission) deliverLocally(ctx context.Context, prepared preparedMessage, authProperty string, submittedBy string) error {
	if len(prepared.local) == 0 {
		return nil
	}
	assessment := spam.Assessment{
		AuthResults: map[string]any{"auth": "pass", "submitted_by": submittedBy},
		Header:      s.publicHostname + "; auth=pass " + authProperty,
	}
	_, err := s.local.Deliver(ctx, prepared.signed, prepared.local, assessment)
	if errors.Is(err, mailstore.ErrOverQuota) {
		return ErrRecipientOverQuota
	}
	return err
}

func lockSenderDomain(ctx context.Context, client *ent.Client, domain string) error {
	locked, err := client.DKIMKey.Update().Where(dkimkey.DomainEQ(domain)).SetDomain(domain).Save(ctx)
	if err != nil {
		return err
	}
	if locked == 0 {
		return ErrDKIMKeyNotFound
	}
	return nil
}

type sendScope struct {
	limits Limits
	jobs   predicate.OutboundJob
}

func (s *Submission) mailboxScope(mbox *ent.Mailbox) sendScope {
	return sendScope{limits: s.limitsFor(mbox), jobs: outboundjob.MailboxIDEQ(mbox.ID)}
}

func (s *Submission) domainScope(domain string) sendScope {
	return sendScope{limits: s.domainDefaults(), jobs: outboundjob.SenderDomainEQ(domain)}
}

func (s *Submission) enforceLimits(ctx context.Context, client *ent.Client, scope sendScope, recipientCount int) error {
	limits := scope.limits
	if limits.RecipientsPerMessage > 0 && int64(recipientCount) > limits.RecipientsPerMessage {
		return ErrTooManyRecipients
	}
	if limits.PerHour > 0 {
		count, err := recipientsSince(ctx, client, scope.jobs, time.Now().Add(-time.Hour))
		if err != nil {
			return err
		}
		if count+int64(recipientCount) > limits.PerHour {
			return ErrRateLimited
		}
	}
	if limits.PerDay > 0 {
		count, err := recipientsSince(ctx, client, scope.jobs, time.Now().Add(-24*time.Hour))
		if err != nil {
			return err
		}
		if count+int64(recipientCount) > limits.PerDay {
			return ErrRateLimited
		}
	}
	return nil
}

func recipientsSince(ctx context.Context, client *ent.Client, jobs predicate.OutboundJob, since time.Time) (int64, error) {
	found, err := client.OutboundJob.Query().Where(jobs, outboundjob.CreatedAtGTE(since)).Select(outboundjob.FieldRecipients).All(ctx)
	if err != nil {
		return 0, err
	}
	var count int64
	for _, job := range found {
		count += int64(len(job.Recipients))
	}
	return count, nil
}

func (s *Submission) limitsFor(mbox *ent.Mailbox) Limits {
	limits := s.defaults()
	if value, ok := mbox.OutboundLimits["per_hour"]; ok {
		limits.PerHour = value
	}
	if value, ok := mbox.OutboundLimits["per_day"]; ok {
		limits.PerDay = value
	}
	if value, ok := mbox.OutboundLimits["recipients_per_message"]; ok {
		limits.RecipientsPerMessage = value
	}
	return limits
}

func outboundRecipients(recipients []string, metadata mailparse.Metadata) []string {
	if len(recipients) > 0 {
		return dedupeAddresses(recipients)
	}
	values := make([]string, 0, len(metadata.To)+len(metadata.CC)+len(metadata.BCC))
	values = append(values, metadata.To...)
	values = append(values, metadata.CC...)
	values = append(values, metadata.BCC...)
	return dedupeAddresses(values)
}

func dedupeAddresses(values []string) []string {
	seen := map[string]struct{}{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		address := value
		if parsed, err := mail.ParseAddress(value); err == nil {
			address = parsed.Address
		}
		key := strings.ToLower(strings.TrimSpace(address))
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, address)
	}
	return result
}

func ReturnPath(messageID, domain string) string {
	return "bounces+" + messageID + "@" + domain
}

func createMessage(ctx context.Context, client *ent.Client, id string, traceID string, key string, raw []byte, metadata mailparse.Metadata) (*ent.Message, error) {
	create := client.Message.Create().
		SetID(id).
		SetTraceID(traceID).
		SetBlobKey(key).
		SetSha256(sha256Hex(raw)).
		SetSizeBytes(int64(len(raw))).
		SetHeaders(metadata.Headers).
		SetHeaderBlock(metadata.HeaderBlock).
		SetReferenceIds(metadata.ReferenceIDs).
		SetFromAddresses(metadata.From).
		SetToAddresses(metadata.To).
		SetCcAddresses(metadata.CC).
		SetBccAddresses(metadata.BCC).
		SetSubject(metadata.Subject).
		SetTextBodyExtract(metadata.TextExtract).
		SetHTMLBodyExtract(metadata.HTMLExtract).
		SetAttachments(metadata.Attachments).
		SetAuthResults(map[string]any{})
	if metadata.RFCMessageID != "" {
		create.SetRfcMessageID(metadata.RFCMessageID)
	}
	if metadata.Date != nil {
		create.SetDate(*metadata.Date)
	}
	return create.Save(ctx)
}

func signMessage(raw []byte, key *ent.DKIMKey) ([]byte, error) {
	signer, err := parsePrivateKey(key.PrivateKeyPem)
	if err != nil {
		return nil, err
	}
	var signed bytes.Buffer
	err = dkim.Sign(&signed, bytes.NewReader(raw), &dkim.SignOptions{
		Domain:                 key.Domain,
		Selector:               key.Selector,
		Signer:                 signer,
		Hash:                   crypto.SHA256,
		HeaderCanonicalization: dkim.CanonicalizationRelaxed,
		BodyCanonicalization:   dkim.CanonicalizationRelaxed,
		HeaderKeys: []string{
			"From", "To", "Cc", "Subject", "Date", "Message-ID", "Reply-To", "In-Reply-To", "References", "MIME-Version", "Content-Type", "X-Haitatsu-Trace-ID", "X-Haitatsu-Node",
		},
	})
	if err != nil {
		return nil, err
	}
	return signed.Bytes(), nil
}

func parsePrivateKey(value string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(value))
	if block == nil {
		return nil, fmt.Errorf("invalid private key")
	}
	return x509.ParsePKCS1PrivateKey(block.Bytes)
}

type senderCheck func(address string) (bool, error)

func normalizeSubmittedMessage(raw []byte, from string, fromAllowed senderCheck, messageID string, hostname string, traceID string, node string) ([]byte, error) {
	if header, _ := mailparse.SplitHeaderBody(raw); !validHeaderFieldNames(header) {
		return nil, ErrInvalidHeader
	}
	var fromErr error
	normalized, err := mailparse.InjectHeaders(raw, func(h textproto.MIMEHeader) {
		if h.Get("From") == "" {
			h.Set("From", from)
		} else {
			fromErr = checkFromHeader(h.Values("From"), fromAllowed)
		}
		if h.Get("Date") == "" {
			h.Set("Date", time.Now().UTC().Format(time.RFC1123Z))
		}
		if h.Get("Message-ID") == "" {
			h.Set("Message-ID", "<"+messageID+"@"+hostname+">")
		}
		h.Del("Bcc")
		h.Set("X-Haitatsu-Trace-ID", traceID)
		h.Set("X-Haitatsu-Node", node)
	})
	if err == nil {
		if fromErr != nil {
			return nil, fromErr
		}
		return normalized, nil
	}
	return normalizeSubmittedMessageFallback(raw, from, fromAllowed, messageID, hostname, traceID, node)
}

func normalizeSubmittedMessageFallback(raw []byte, from string, fromAllowed senderCheck, messageID string, hostname string, traceID string, node string) ([]byte, error) {
	header, body := mailparse.SplitHeaderBody(raw)
	header = mailparse.RemoveHeaderField(mailparse.StripHaitatsuHeaders(header), "Bcc")
	var extra [][]byte
	if values := headerValues(header, "From"); len(values) == 0 {
		extra = append(extra, []byte("From: "+from))
	} else if err := checkFromHeader(values, fromAllowed); err != nil {
		return nil, err
	}
	if !hasHeader(header, "Date") {
		extra = append(extra, []byte("Date: "+time.Now().UTC().Format(time.RFC1123Z)))
	}
	if !hasHeader(header, "Message-ID") {
		extra = append(extra, []byte("Message-ID: <"+messageID+"@"+hostname+">"))
	}
	extra = append(extra,
		[]byte("X-Haitatsu-Trace-ID: "+traceID),
		[]byte("X-Haitatsu-Node: "+node),
	)
	header = mailparse.AppendHeaderFields(header, extra...)
	return mailparse.JoinHeaderBody(header, body), nil
}

// checkFromHeader rejects the submission unless every address in the From
// header is one the submitting mailbox is authorized to send as.
func checkFromHeader(values []string, fromAllowed senderCheck) error {
	for _, value := range values {
		list, err := mail.ParseAddressList(value)
		if err != nil || len(list) == 0 {
			return ErrSenderNotAllowed
		}
		for _, addr := range list {
			allowed, err := fromAllowed(addr.Address)
			if err != nil {
				return err
			}
			if !allowed {
				return ErrSenderNotAllowed
			}
		}
	}
	return nil
}

func validHeaderFieldNames(header []byte) bool {
	for i, line := range strings.Split(string(header), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if i == 0 {
				return false
			}
			continue
		}
		name, _, ok := strings.Cut(line, ":")
		if !ok || name == "" {
			return false
		}
		for j := 0; j < len(name); j++ {
			if name[j] < 33 || name[j] > 126 {
				return false
			}
		}
	}
	return true
}

func hasHeader(header []byte, key string) bool {
	return len(headerValues(header, key)) > 0
}

// headerValues returns the unfolded values of every field named key in a raw
// header block.
func headerValues(header []byte, key string) []string {
	prefix := strings.ToLower(key) + ":"
	var values []string
	current := -1
	for _, line := range strings.Split(string(header), "\n") {
		line = strings.TrimRight(line, "\r")
		if current >= 0 && len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			values[current] += " " + strings.TrimSpace(line)
			continue
		}
		current = -1
		if strings.HasPrefix(strings.ToLower(line), prefix) {
			values = append(values, strings.TrimSpace(line[len(prefix):]))
			current = len(values) - 1
		}
	}
	return values
}

func messageObjectKey(t time.Time, messageID string) string {
	return fmt.Sprintf("messages/%04d/%02d/%02d/%s.eml", t.Year(), t.Month(), t.Day(), messageID)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func addressDomain(address string) string {
	_, domain, _ := strings.Cut(strings.ToLower(address), "@")
	return domain
}
