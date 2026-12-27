package mailcow

// Mail domains and the Cloudflare plugin. A mail domain needs no website: its
// records go into the Cloudflare account connected for the account that owns
// it, and the Cloudflare page lists it next to the sites.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/joshuadouch/berth/internal/plugin"
)

// cloudflareHost is what the Cloudflare plugin offers other plugins.
type cloudflareHost interface {
	// ZoneToken returns the token connected for an account when it can see
	// the zone that holds host.
	ZoneToken(ctx context.Context, account, host string) (token string, ok bool)
	// ProveZone reports whether the account controls host's zone through a
	// Cloudflare token of its own.
	ProveZone(ctx context.Context, account, host string) bool
}

func (p *Plugin) cloudflare(ctx context.Context) (cloudflareHost, bool) {
	if p.host == nil {
		return nil, false
	}
	other, ok := p.host.Plugin(ctx, "cloudflare")
	if !ok {
		return nil, false
	}
	h, ok := other.(cloudflareHost)
	return h, ok
}

// cloudflareOffered reports whether an account has the Cloudflare page.
func (p *Plugin) cloudflareOffered(ctx context.Context, account string) bool {
	other, ok := p.host.Plugin(ctx, "cloudflare")
	if !ok {
		return false
	}
	g, ok := other.(plugin.Gate)
	return ok && g.AllowAccount(ctx, account)
}

// dnsPlan works out the records an existing mail domain needs, and how it
// looks in SES. err is set when mailcow or SES could not be asked, so the
// plan may lack records or have the wrong SPF: show it, but do not write it.
func (p *Plugin) dnsPlan(ctx context.Context, c plugin.Config, mc *Client, d string) (Plan, map[string]any, error) {
	dkim, err := mc.DKIM(ctx, d)
	plan := Plan{Domain: d, MailHost: mailHost(c), DKIM: dkim, DMARC: c.Str("dmarc")}
	view := map[string]any{"configured": false}
	s := p.ses(c)
	if s == nil {
		return plan, view, err
	}
	view["configured"] = true
	id, sesErr := s.Identity(ctx, d)
	switch {
	case isSESType(sesErr, "NotFoundException"):
		view["identity"] = false
	case sesErr != nil:
		view["error"] = sesErr.Error()
		err = sesErr
	default:
		view["identity"] = true
		view["verified"] = id.VerifiedForSending
		view["dkim_status"] = id.Dkim.Status
		view["mail_from"] = id.MailFrom.Domain
		view["mail_from_status"] = id.MailFrom.Status
		plan.SES, plan.Tokens, plan.Region = true, id.Dkim.Tokens, s.Region
		plan.DKIMZone = id.Dkim.HostedZone
		if id.MailFrom.Domain != "" {
			plan.MailFrom = strings.TrimSuffix(id.MailFrom.Domain, "."+d)
		}
	}
	return plan, view, err
}

// check checks (and maybe creates) records, then makes sure the ones that are
// in a zone Berth reads directly can also be seen from the internet.
func (p *Plugin) check(ctx context.Context, d DNS, where string, recs []Record, create bool) []Record {
	recs = Check(ctx, d, recs, create)
	if where == "cloudflare" || where == "berth" {
		CheckLive(ctx, PublicDNS, recs)
	}
	return recs
}

// sesOff lists the domains an admin switched SES off for.
func (p *Plugin) sesOff(ctx context.Context) map[string]bool {
	m := map[string]bool{}
	_ = p.host.GetData(ctx, "ses_off", &m)
	if m == nil {
		m = map[string]bool{}
	}
	return m
}

func (p *Plugin) setSESOff(ctx context.Context, domain string, off bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.sesOff(ctx)
	if m[domain] == off {
		return
	}
	if off {
		m[domain] = true
	} else {
		delete(m, domain)
	}
	_ = p.host.SetData(ctx, "ses_off", m)
}

// sesUnfinished reports whether a domain was added to SES but never verified,
// so setting it up again should carry on with SES.
func (p *Plugin) sesUnfinished(ctx context.Context, c plugin.Config, domain string) bool {
	s := p.ses(c)
	if s == nil || p.sesOff(ctx)[domain] {
		return false
	}
	id, err := s.Identity(ctx, domain)
	return err == nil && !id.VerifiedForSending
}

func (p *Plugin) dnsStates(ctx context.Context) map[string]plugin.MailDNS {
	m := map[string]plugin.MailDNS{}
	_ = p.host.GetData(ctx, "dns", &m)
	if m == nil {
		m = map[string]plugin.MailDNS{}
	}
	return m
}

// saveDNS keeps how a domain's records looked, for the Cloudflare page.
func (p *Plugin) saveDNS(ctx context.Context, domain, where string, recs []Record, err error) {
	s := plugin.MailDNS{Where: where, Records: len(recs), Checked: time.Now().UTC()}
	for _, r := range recs {
		switch r.Status {
		case "missing":
			s.Missing++
		case "conflict":
			s.Conflict++
		case "not_live":
			s.NotLive++
		case "error":
			s.Failed++
			if s.Error == "" {
				s.Error = r.Error
			}
		}
	}
	if err != nil {
		s.Error = err.Error()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.dnsStates(ctx)
	m[domain] = s
	_ = p.host.SetData(ctx, "dns", m)
}

// dropDNS forgets a deleted domain; p.mu is held.
func (p *Plugin) dropDNS(ctx context.Context, domain string) {
	m := p.dnsStates(ctx)
	if _, ok := m[domain]; ok {
		delete(m, domain)
		_ = p.host.SetData(ctx, "dns", m)
	}
}

// MailDNS lists an account's mail domains ("" = everyone's) with how their
// records looked when last checked. The Cloudflare plugin shows them.
func (p *Plugin) MailDNS(ctx context.Context, account string) ([]plugin.MailDNS, error) {
	c, err := p.host.Config(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ds, err := p.mailcow(c).Domains(ctx)
	if err != nil {
		return nil, err
	}
	owners, states, admin := p.owners(ctx), p.dnsStates(ctx), p.host.AdminAccount(ctx)
	out := []plugin.MailDNS{}
	for _, d := range ds {
		owner := admin
		if o, ok := owners[d.Name]; ok {
			owner = o.Account
		}
		if account != "" && owner != account {
			continue
		}
		s := states[d.Name]
		s.Domain, s.Account = d.Name, owner
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Domain < out[j].Domain })
	return out, nil
}

// SyncMailDNS checks the records of an account's mail domains ("" =
// everyone's) that are in Cloudflare and creates the missing ones. It returns
// how many domains are there. Domains hosted elsewhere are only noted.
func (p *Plugin) SyncMailDNS(ctx context.Context, account string) (int, error) {
	c, err := p.host.Config(ctx)
	if err != nil {
		return 0, err
	}
	ds, err := p.MailDNS(ctx, account)
	if err != nil {
		return 0, err
	}
	mc := p.mailcow(c)
	var wg sync.WaitGroup
	var mu sync.Mutex
	n := 0
	slots := make(chan struct{}, 4)
	for _, d := range ds {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			dns, where := p.dnsForDomain(ctx, c, d.Account, d.Domain)
			if where != "cloudflare" {
				p.saveDNS(ctx, d.Domain, where, nil, nil)
				return
			}
			mu.Lock()
			n++
			mu.Unlock()
			plan, _, err := p.dnsPlan(ctx, c, mc, d.Domain)
			if err != nil {
				p.saveDNS(ctx, d.Domain, where, nil, err)
				return
			}
			recs := p.check(ctx, dns, where, plan.Records(), c.Bool("dns_create"))
			p.saveDNS(ctx, d.Domain, where, recs, nil)
			made := 0
			for _, r := range recs {
				if r.Status == "created" {
					made++
				}
			}
			if made > 0 {
				p.host.Event(ctx, "info", fmt.Sprintf("%s: created %d mail DNS record(s) in Cloudflare", d.Domain, made))
			}
		}()
	}
	wg.Wait()
	return n, nil
}
