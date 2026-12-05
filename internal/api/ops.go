package api

import (
	"context"
	"net"
	"regexp"
	"strings"

	"entgo.io/ent/dialect/sql"
	"github.com/gofiber/fiber/v3"

	"github.com/zephyraoss/haitatsu/internal/database/ent"
	"github.com/zephyraoss/haitatsu/internal/database/ent/dkimkey"
	"github.com/zephyraoss/haitatsu/internal/database/ent/mailbox"
	"github.com/zephyraoss/haitatsu/internal/database/ent/route"
)

var domainNamePattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type dnsCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

func (h *Handler) reloadConfig(c fiber.Ctx) error {
	if h.reloader == nil {
		return problem(c, fiber.StatusServiceUnavailable, "reload_unavailable", "Config reload is unavailable")
	}
	if err := h.reloader.Reload(c.Context()); err != nil {
		return problem(c, fiber.StatusConflict, "reload_failed", err.Error())
	}
	return empty(c)
}

func (h *Handler) checkDNS(c fiber.Ctx) error {
	domain := strings.ToLower(strings.TrimSpace(c.Params("domain")))
	if domain == "" {
		return problem(c, fiber.StatusBadRequest, "domain_required", "Domain is required")
	}
	if len(domain) > 253 || !domainNamePattern.MatchString(domain) {
		return problem(c, fiber.StatusBadRequest, "domain_invalid", "Domain is not a valid hostname")
	}
	hosted, err := h.domainHosted(c.Context(), domain)
	if err != nil {
		return problem(c, fiber.StatusInternalServerError, "domain_lookup_failed", err.Error())
	}
	if !hosted {
		return problem(c, fiber.StatusNotFound, "domain_not_hosted", "Domain has no DKIM key, mailbox, or route on this server")
	}
	checks := []dnsCheck{
		h.checkMX(domain),
		h.checkDKIM(c, domain),
		checkTXT("spf", domain, "v=spf1"),
		checkTXT("dmarc", "_dmarc."+domain, "v=DMARC1"),
	}
	return data(c, fiber.Map{"domain": domain, "checks": checks})
}

func (h *Handler) domainHosted(ctx context.Context, domain string) (bool, error) {
	if ok, err := h.client.DKIMKey.Query().Where(dkimkey.DomainEQ(domain)).Exist(ctx); err != nil || ok {
		return ok, err
	}
	if ok, err := h.client.Mailbox.Query().Where(sql.FieldHasSuffixFold(mailbox.FieldPrimaryAddress, "@"+domain)).Exist(ctx); err != nil || ok {
		return ok, err
	}
	return h.client.Route.Query().Where(sql.FieldHasSuffixFold(route.FieldSourceAddress, "@"+domain)).Exist(ctx)
}

func (h *Handler) checkMX(domain string) dnsCheck {
	mx, err := net.LookupMX(domain)
	if err != nil || len(mx) == 0 {
		return dnsCheck{Name: "mx", Status: "missing", Message: "No MX records found"}
	}
	inbound := h.config.Get().InboundHostnames()
	for _, record := range mx {
		if mxTargetsInboundHost(record.Host, inbound) {
			return dnsCheck{Name: "mx", Status: "ok", Message: "MX points to a configured inbound host"}
		}
	}
	return dnsCheck{Name: "mx", Status: "warning", Message: "MX records do not point to any configured inbound host (" + strings.Join(inbound, ", ") + ")"}
}

func mxTargetsInboundHost(target string, inbound []string) bool {
	target = strings.TrimSuffix(strings.ToLower(target), ".")
	for _, hostname := range inbound {
		if target == hostname {
			return true
		}
	}
	return false
}

func (h *Handler) checkDKIM(c fiber.Ctx, domain string) dnsCheck {
	key, err := h.newestDKIMKey(c.Context(), domain)
	if err != nil {
		return dnsCheck{Name: "dkim", Status: "missing", Message: "No DKIM key generated for domain"}
	}
	name := key.Selector + "._domainkey." + domain
	records, err := net.LookupTXT(name)
	if err != nil || len(records) == 0 {
		return dnsCheck{Name: "dkim", Status: "missing", Message: "No DKIM TXT record found"}
	}
	for _, record := range records {
		if strings.Contains(record, "v=DKIM1") {
			return dnsCheck{Name: "dkim", Status: "ok", Message: "DKIM TXT record exists"}
		}
	}
	return dnsCheck{Name: "dkim", Status: "warning", Message: "DKIM TXT record does not look valid"}
}

func (h *Handler) newestDKIMKey(ctx context.Context, domain string) (*ent.DKIMKey, error) {
	return h.client.DKIMKey.Query().Where(dkimkey.DomainEQ(domain)).Order(dkimkey.ByCreatedAt(sql.OrderDesc()), dkimkey.ByID(sql.OrderDesc())).First(ctx)
}

func checkTXT(name string, domain string, prefix string) dnsCheck {
	records, err := net.LookupTXT(domain)
	if err != nil || len(records) == 0 {
		return dnsCheck{Name: name, Status: "missing", Message: "TXT record not found"}
	}
	for _, record := range records {
		if strings.HasPrefix(record, prefix) {
			return dnsCheck{Name: name, Status: "ok", Message: "TXT record exists"}
		}
	}
	return dnsCheck{Name: name, Status: "warning", Message: "TXT record exists but expected policy was not found"}
}
