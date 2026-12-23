package cloudflare

import (
	"context"
	"fmt"
	"time"

	"github.com/joshuadouch/berth/internal/plugin"
)

// mailPlugin is what the mail plugin offers this one. Its domains need no
// website: they are listed here, and their mail records follow the account's
// Cloudflare connection.
type mailPlugin interface {
	MailDNS(ctx context.Context, account string) ([]plugin.MailDNS, error)
	SyncMailDNS(ctx context.Context, account string) (int, error)
}

func (p *Plugin) mail(ctx context.Context) (mailPlugin, bool) {
	other, ok := p.host.Plugin(ctx, "mailcow")
	if !ok {
		return nil, false
	}
	m, ok := other.(mailPlugin)
	return m, ok
}

// syncMail brings the mail records of an account's domains ("" = everyone's)
// up to date and returns how many of the domains are in Cloudflare.
func (p *Plugin) syncMail(ctx context.Context, account string) (int, error) {
	m, ok := p.mail(ctx)
	if !ok {
		return 0, nil
	}
	return m.SyncMailDNS(ctx, account)
}

// ZoneToken returns the token connected for an account when it can see the
// zone that holds host. The mail plugin writes a domain's records with it.
func (p *Plugin) ZoneToken(ctx context.Context, account, host string) (string, bool) {
	tok, _ := p.token(ctx, account)
	if tok == "" {
		return "", false
	}
	if _, _, err := p.client(tok).Zone(ctx, host); err != nil {
		return "", false
	}
	return tok, true
}

// ProveZone reports whether an account controls the zone that holds host: the
// zone is active (anyone can add someone else's domain to Cloudflare, but it
// stays pending until its nameservers change) and the account's own token can
// write to it. The server's token proves nothing about who is using it.
func (p *Plugin) ProveZone(ctx context.Context, account, host string) bool {
	tok, own := p.token(ctx, account)
	if tok == "" || !own {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cl := p.client(tok)
	id, _, err := cl.Zone(ctx, host)
	if err != nil {
		return false
	}
	var z struct {
		Status string `json:"status"`
	}
	if err := cl.call(ctx, "GET", "/zones/"+id, nil, &z); err != nil || z.Status != "active" {
		return false
	}
	rec, err := cl.CreateRecord(ctx, id, Record{Type: "TXT", Name: "_berth-verify." + host,
		Content: fmt.Sprintf("\"berth-check=%d\"", time.Now().UnixNano()), TTL: 60, Comment: ManagedComment})
	if err != nil {
		return false
	}
	_ = cl.DeleteRecord(context.WithoutCancel(ctx), id, rec.ID)
	return true
}
