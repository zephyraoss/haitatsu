package inbound

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/zephyraoss/haitatsu/internal/bounce"
	"github.com/zephyraoss/haitatsu/internal/certs"
	"github.com/zephyraoss/haitatsu/internal/config"
	"github.com/zephyraoss/haitatsu/internal/mailparse"
	"github.com/zephyraoss/haitatsu/internal/mailstore"
	"github.com/zephyraoss/haitatsu/internal/messages"
	"github.com/zephyraoss/haitatsu/internal/metrics"
	"github.com/zephyraoss/haitatsu/internal/ratelimit"
	"github.com/zephyraoss/haitatsu/internal/routing"
	"github.com/zephyraoss/haitatsu/internal/spam"
)

const maxBounceRecipients = 10

const spamCheckTimeout = 30 * time.Second

type Server struct {
	server *smtp.Server
	perIP  *ratelimit.ConcurrencyGate
	global *ratelimit.ConcurrencyGate
}

type Options struct {
	MaxMessageBytes     int64
	MaxRecipients       int
	MaxConnectionsPerIP int
	MaxConnections      int
	MessagesPerMinute   int
}

func New(cfg config.SMTPConfig, domain string, tlsConfig *tls.Config, resolver *routing.Resolver, messages *messages.Service, bounces *bounce.Handler, spamChecker *spam.Checker, m *metrics.Metrics, opts Options) *Server {
	backend := &backend{
		resolver: resolver,
		messages: messages,
		bounces:  bounces,
		spam:     spamChecker,
		metrics:  m,
		limiter:  ratelimit.New(float64(opts.MessagesPerMinute)/60, opts.MessagesPerMinute),
	}
	server := smtp.NewServer(backend)
	server.Addr = cfg.InboundAddr
	server.Domain = domain
	server.TLSConfig = certs.WithALPN(tlsConfig, "smtp")
	server.ReadTimeout = 60 * time.Second
	server.WriteTimeout = 60 * time.Second
	server.MaxMessageBytes = opts.MaxMessageBytes
	server.MaxRecipients = opts.MaxRecipients
	server.MaxLineLength = 4000
	server.AllowInsecureAuth = false
	return &Server{server: server, perIP: ratelimit.NewConcurrencyGate(opts.MaxConnectionsPerIP), global: ratelimit.NewConcurrencyGate(opts.MaxConnections)}
}

func (s *Server) Listen() error {
	listener, err := net.Listen("tcp", s.server.Addr)
	if err != nil {
		return err
	}
	return s.Serve(listener)
}

func (s *Server) Serve(listener net.Listener) error {
	err := s.server.Serve(&limitedListener{Listener: listener, perIP: s.perIP, global: s.global})
	if errors.Is(err, smtp.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) Shutdown(ctx context.Context) error {
	return s.server.Shutdown(ctx)
}

type backend struct {
	resolver *routing.Resolver
	messages *messages.Service
	bounces  *bounce.Handler
	spam     *spam.Checker
	metrics  *metrics.Metrics
	limiter  *ratelimit.Limiter
}

func (b *backend) NewSession(conn *smtp.Conn) (smtp.Session, error) {
	b.metrics.SMTPConnection()
	return &session{backend: b, smtp: smtpContext(conn), limitKey: connectionKey(conn.Conn().RemoteAddr())}, nil
}

type session struct {
	backend    *backend
	smtp       spam.SMTPContext
	limitKey   string
	mailFrom   string
	size       int64
	recipients []routing.Result
	bounceRcpt []bounce.Recipient
	accepted   int
}

func (s *session) Mail(from string, opts *smtp.MailOptions) error {
	if !s.backend.limiter.Allow(s.limitKey) {
		return &smtp.SMTPError{Code: 450, EnhancedCode: smtp.EnhancedCode{4, 7, 1}, Message: "rate limit exceeded, try again later"}
	}
	s.mailFrom = from
	s.smtp.MailFrom = from
	s.size = 0
	if opts != nil {
		s.size = opts.Size
	}
	s.recipients = nil
	s.bounceRcpt = nil
	s.accepted = 0
	return nil
}

func (s *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	if recipient, bounceDomain, valid := s.backend.bounces.ParseRecipient(context.Background(), to); bounceDomain {
		if !valid {
			return &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 1, 1}, Message: "invalid bounce recipient"}
		}
		for _, existing := range s.bounceRcpt {
			if existing.MessageID == recipient.MessageID {
				return nil
			}
		}
		if len(s.bounceRcpt) >= maxBounceRecipients {
			return &smtp.SMTPError{Code: 452, EnhancedCode: smtp.EnhancedCode{4, 5, 3}, Message: "too many bounce recipients"}
		}
		if err := s.chargeRecipient(); err != nil {
			return err
		}
		s.bounceRcpt = append(s.bounceRcpt, recipient)
		return nil
	}

	result, ok, err := s.backend.resolver.Resolve(context.Background(), to)
	if err != nil {
		return temporarySMTPError("temporary local problem")
	}
	if !ok {
		return &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 1, 1}, Message: "unknown recipient"}
	}
	deliverable := result.Mailboxes[:0]
	for _, mbox := range result.Mailboxes {
		if mailstore.OverQuota(mbox) || mailstore.OverQuotaWith(mbox, s.size) {
			s.backend.metrics.MailboxOverQuota()
			continue
		}
		deliverable = append(deliverable, mbox)
	}
	if len(deliverable) == 0 {
		return overQuotaSMTPError()
	}
	if err := s.chargeRecipient(); err != nil {
		return err
	}
	result.Mailboxes = deliverable
	s.recipients = append(s.recipients, result)
	return nil
}

// chargeRecipient spends a rate-limit token for every accepted recipient after
// the first, which is already covered by the token spent on MAIL FROM.
func (s *session) chargeRecipient() error {
	if s.accepted > 0 && !s.backend.limiter.Allow(s.limitKey) {
		return &smtp.SMTPError{Code: 450, EnhancedCode: smtp.EnhancedCode{4, 7, 1}, Message: "rate limit exceeded, try again later"}
	}
	s.accepted++
	return nil
}

func (s *session) Data(r io.Reader) error {
	if len(s.recipients) == 0 && len(s.bounceRcpt) == 0 {
		return &smtp.SMTPError{Code: 554, EnhancedCode: smtp.EnhancedCode{5, 5, 1}, Message: "no valid recipients"}
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return temporarySMTPError("temporary local problem")
	}
	if err := s.backend.bounces.Record(context.Background(), s.bounceRcpt, raw); err != nil {
		slog.Error("bounce processing failed", "error", err)
		return temporarySMTPError("temporary local problem")
	}
	if len(s.recipients) == 0 {
		return nil
	}
	normalized := mailparse.NormalizeMessage(raw)
	metadata := mailparse.Parse(normalized)
	spamCtx, cancel := context.WithTimeout(context.Background(), spamCheckTimeout)
	assessment, err := s.backend.spam.CheckParsed(spamCtx, normalized, metadata, s.smtp, s.recipients)
	cancel()
	if err != nil {
		slog.Error("inbound spam check failed", "error", err)
		return temporarySMTPError("temporary local problem")
	}
	if assessment.Reject {
		return &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "message rejected by policy"}
	}
	if _, err := s.backend.messages.DeliverParsed(context.Background(), normalized, metadata, s.recipients, assessment); err != nil {
		if errors.Is(err, messages.ErrOverQuota) {
			return overQuotaSMTPError()
		}
		slog.Error("inbound delivery failed", "error", err)
		return temporarySMTPError("temporary local problem")
	}
	return nil
}

func (s *session) Reset() {
	s.mailFrom = ""
	s.size = 0
	s.recipients = nil
	s.bounceRcpt = nil
	s.accepted = 0
}

func (s *session) Logout() error {
	return nil
}

func overQuotaSMTPError() *smtp.SMTPError {
	return &smtp.SMTPError{Code: 452, EnhancedCode: smtp.EnhancedCode{4, 2, 2}, Message: "mailbox over quota"}
}

func temporarySMTPError(message string) *smtp.SMTPError {
	return &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: message}
}

func smtpContext(conn *smtp.Conn) spam.SMTPContext {
	remoteIP, _, _ := net.SplitHostPort(conn.Conn().RemoteAddr().String())
	_, tlsUsed := conn.TLSConnectionState()
	return spam.SMTPContext{RemoteIP: remoteIP, HELO: conn.Hostname(), TLS: tlsUsed}
}
