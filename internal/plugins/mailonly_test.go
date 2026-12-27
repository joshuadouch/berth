package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joshuadouch/berth/internal/model"
	"github.com/joshuadouch/berth/internal/plugin"
	"github.com/joshuadouch/berth/internal/plugins/cloudflare"
	"github.com/joshuadouch/berth/internal/plugins/mailcow"
	"github.com/joshuadouch/berth/internal/store"
)

// cfFake is a Cloudflare API whose tokens each see some zones.
type cfFake struct {
	mu     sync.Mutex
	zones  map[string][]string // token → zones
	status map[string]string   // zone → status
	recs   map[string]map[string]any
	next   int
}

func (f *cfFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ok := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": v}) }
	no := func() {
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"success":false,"errors":[{"message":"denied"}]}`))
	}
	mine := f.zones[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	q := r.URL.Query()
	if r.URL.Path == "/user/tokens/verify" {
		ok(map[string]string{"status": "active"})
		return
	}
	if r.URL.Path == "/zones" {
		out := []map[string]string{}
		for _, z := range mine {
			if q.Get("name") == "" || q.Get("name") == z {
				out = append(out, map[string]string{"id": z, "name": z})
			}
		}
		ok(out)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/zones/"), "/")
	seen := false
	for _, z := range mine {
		seen = seen || z == parts[0]
	}
	switch {
	case !seen:
		no()
	case len(parts) == 1:
		ok(map[string]string{"status": f.status[parts[0]]})
	case r.Method == "GET":
		out := []map[string]any{}
		for _, rec := range f.recs {
			if rec["name"] == q.Get("name") && (q.Get("type") == "" || rec["type"] == q.Get("type")) {
				out = append(out, rec)
			}
		}
		ok(out)
	case r.Method == "POST":
		var rec map[string]any
		_ = json.NewDecoder(r.Body).Decode(&rec)
		f.next++
		rec["id"] = fmt.Sprint("r", f.next)
		f.recs[rec["id"].(string)] = rec
		ok(rec)
	case r.Method == "DELETE":
		delete(f.recs, parts[2])
		ok(map[string]string{})
	default:
		no()
	}
}

func (f *cfFake) has(typ, name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.recs {
		if r["type"] == typ && r["name"] == name {
			return true
		}
	}
	return false
}

// mcFake is a mailcow that holds domains.
type mcFake struct {
	mu       sync.Mutex
	domains  map[string]map[string]any
	dkimDown bool
}

func (f *mcFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/api/v1/")
	out := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case p == "get/domain/all":
		l := []any{}
		for _, d := range f.domains {
			l = append(l, d)
		}
		out(l)
	case strings.HasPrefix(p, "get/domain/"):
		if d, ok := f.domains[strings.TrimPrefix(p, "get/domain/")]; ok {
			out(d)
		} else {
			out([]any{})
		}
	case p == "add/domain":
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		n := b["domain"].(string)
		f.domains[n] = map[string]any{"domain_name": n, "active": "1", "relayhost": "0"}
		out([]any{map[string]any{"type": "success", "msg": "ok"}})
	case strings.HasPrefix(p, "get/dkim/"):
		if f.dkimDown {
			w.WriteHeader(500)
			return
		}
		out(map[string]any{"dkim_selector": "dkim", "dkim_txt": "v=DKIM1;k=rsa;p=AAAA"})
	default:
		out([]any{})
	}
}

// noDNS is a public DNS that has none of the records.
type noDNS struct{}

func (noDNS) Lookup(context.Context, string, string) ([]string, error) { return nil, nil }

// TestMailOnlyDomainInCloudflare follows an email-only customer (no website)
// whose domain is in their own Cloudflare account.
func TestMailOnlyDomainInCloudflare(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cf := &cfFake{recs: map[string]map[string]any{},
		zones:  map[string][]string{"dana": {"dana.test", "victim.test"}, "server": {"admin.test"}},
		status: map[string]string{"dana.test": "active", "victim.test": "pending", "admin.test": "active"}}
	mc := &mcFake{domains: map[string]map[string]any{"admin.test": {"domain_name": "admin.test", "active": "1", "relayhost": "0"}}}
	cfs, mcs := httptest.NewServer(cf), httptest.NewServer(mc)
	defer cfs.Close()
	defer mcs.Close()
	old := cloudflare.API
	cloudflare.API = cfs.URL
	oldDNS := mailcow.PublicDNS
	mailcow.PublicDNS = noDNS{}
	defer func() { mailcow.PublicDNS = oldDNS }()
	defer func() { cloudflare.API = old }()

	admin := model.User{ID: "u-admin", Username: "admin", Role: model.RoleAdmin, AccountID: "acc-admin", PasswordHash: "x"}
	dana := model.User{ID: "u-dana", Username: "dana", Role: model.RoleCustomer, AccountID: "acc-dana", PasswordHash: "x"}
	_ = st.SavePlan(ctx, model.Plan{ID: "mail", Name: "Email", NoSites: true, MailDomains: 3})
	_ = st.SaveAccount(ctx, model.Account{ID: "acc-admin", Name: "Admin"})
	_ = st.SaveAccount(ctx, model.Account{ID: "acc-dana", Name: "Dana", PlanID: "mail"})
	_ = st.SaveUser(ctx, admin)
	_ = st.SaveUser(ctx, dana)
	cfp := cloudflare.New()
	reg := plugin.NewRegistry(st, nil, mailcow.New(), cfp)
	if _, err := reg.Save(ctx, "mailcow", true, plugin.Config{"url": mcs.URL, "api_key": "key", "mail_host": "mail.host.net"}); err != nil {
		t.Fatal(err)
	}
	// "Manage DNS records for sites" stays off: mail must not depend on it.
	if _, err := reg.Save(ctx, "cloudflare", true, plugin.Config{"token": "server"}); err != nil {
		t.Fatal(err)
	}
	if err := reg.SetAccounts(ctx, "cloudflare", []string{"acc-admin"}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/api/p/{id}/", reg)
	do := func(u model.User, method, path string, body any) (int, map[string]any) {
		var b bytes.Buffer
		_ = json.NewEncoder(&b).Encode(body)
		req := httptest.NewRequest(method, "/api/p/"+path, &b)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req.WithContext(plugin.WithUser(req.Context(), u)))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// A domain set up before Cloudflare is connected gets its records when it is.
	acc, _ := st.Account(ctx, "acc-dana")
	if _, err := reg.Provision(ctx, "mailcow", acc, json.RawMessage(`{"domain":"dana.test"}`)); err != nil {
		t.Fatal(err)
	}
	if cf.has("MX", "dana.test") {
		t.Fatal("wrote to Cloudflare without a connection")
	}
	if code, out := do(dana, "PUT", "cloudflare/account", map[string]string{"token": "dana"}); code != 200 {
		t.Fatal(code, out)
	}
	for i := 0; !cf.has("CNAME", "autoconfig.dana.test") && i < 100; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	for _, r := range [][2]string{{"MX", "dana.test"}, {"TXT", "dana.test"}, {"TXT", "dkim._domainkey.dana.test"}, {"TXT", "_dmarc.dana.test"}, {"CNAME", "autoconfig.dana.test"}} {
		if !cf.has(r[0], r[1]) {
			t.Errorf("no %s record for %s", r[0], r[1])
		}
	}
	if cf.has("A", "dana.test") {
		t.Error("a mail-only domain must not be pointed at the web server")
	}

	// The Cloudflare page lists her domain, and only hers.
	if code, out := do(dana, "POST", "cloudflare/sync", nil); code != 200 || out["mail"] != 1.0 {
		t.Fatal(code, out)
	}
	_, out := do(dana, "GET", "cloudflare/overview", nil)
	l := out["mail"].([]any)
	if len(l) != 1 {
		t.Fatal(l)
	}
	if m := l[0].(map[string]any); m["domain"] != "dana.test" || m["where"] != "cloudflare" || m["missing"] != 0.0 || m["not_live"] == 0.0 {
		t.Fatal(m)
	}

	// An active zone she can write to proves a domain; a pending one (which
	// anyone can add) does not, and nor does the server's token.

	if !cfp.ProveZone(ctx, "acc-dana", "dana.test") {
		t.Error("her active zone should prove the domain")
	}
	if cf.has("TXT", "_berth-verify.dana.test") {
		t.Error("check record left behind")
	}
	if cfp.ProveZone(ctx, "acc-dana", "victim.test") {
		t.Error("a pending zone proved someone else's domain")
	}
	if cfp.ProveZone(ctx, "acc-admin", "admin.test") {
		t.Error("the server's token proved a domain")
	}

	// The admin's token covers the admin's mail domains. Nothing is written
	// while mailcow cannot say what the records should be.
	mc.mu.Lock()
	mc.dkimDown = true
	mc.mu.Unlock()
	do(admin, "POST", "cloudflare/sync", nil)
	if cf.has("TXT", "admin.test") {
		t.Fatal("wrote records from an incomplete plan")
	}
	mc.mu.Lock()
	mc.dkimDown = false
	mc.mu.Unlock()
	if code, out := do(admin, "POST", "cloudflare/sync", nil); code != 200 || out["mail"] != 2.0 {
		t.Fatal(code, out)
	}
	if !cf.has("MX", "admin.test") {
		t.Fatal("no MX for the admin's mail domain")
	}
}
