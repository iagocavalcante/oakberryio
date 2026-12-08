package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iagocavalcante/oakberryio/internal/appconfig"
	"github.com/iagocavalcante/oakberryio/internal/cfdns"
	"github.com/iagocavalcante/oakberryio/internal/tunnel"
)

// fakeDNS is an in-memory DNSClient. zones maps zone name -> id; records maps
// hostname -> record. calls logs every mutation and every lookup so tests can
// assert what oak did and did not touch.
type fakeDNS struct {
	mu        sync.Mutex
	zones     map[string]string
	records   map[string]*cfdns.Record
	calls     []string
	zoneErr   error
	getErr    error
	createErr error
	nextID    int
}

func newFakeDNS(zones ...string) *fakeDNS {
	f := &fakeDNS{zones: map[string]string{}, records: map[string]*cfdns.Record{}}
	for _, z := range zones {
		f.zones[z] = "zone-" + z
	}
	return f
}

func (f *fakeDNS) log(format string, args ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

func (f *fakeDNS) callLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeDNS) FindZone(_ context.Context, host string) (cfdns.Zone, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("zone %s", host)
	if f.zoneErr != nil {
		return cfdns.Zone{}, f.zoneErr
	}
	labels := strings.Split(host, ".")
	for i := 0; len(labels)-i >= 2; i++ {
		name := strings.Join(labels[i:], ".")
		if id, ok := f.zones[name]; ok {
			return cfdns.Zone{ID: id, Name: name}, nil
		}
	}
	return cfdns.Zone{}, fmt.Errorf("%w: %s", cfdns.ErrNoZone, host)
}

func (f *fakeDNS) GetRecord(_ context.Context, _, host string) (*cfdns.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("get %s", host)
	if f.getErr != nil {
		return nil, f.getErr
	}
	if r, ok := f.records[host]; ok {
		cp := *r
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeDNS) put(host, target, comment string, id string) cfdns.Record {
	r := cfdns.Record{ID: id, Type: "CNAME", Name: host, Content: target, Proxied: true, Comment: comment}
	f.records[host] = &r
	return r
}

func (f *fakeDNS) CreateCNAME(_ context.Context, _, host, target string) (cfdns.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("create %s %s", host, target)
	if f.createErr != nil {
		return cfdns.Record{}, f.createErr
	}
	f.nextID++
	return f.put(host, target, cfdns.ManagedComment, fmt.Sprintf("rec-%d", f.nextID)), nil
}

func (f *fakeDNS) ReplaceRecord(_ context.Context, _, id, host, target string) (cfdns.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("replace %s %s", host, target)
	return f.put(host, target, cfdns.ManagedComment, id), nil
}

func (f *fakeDNS) DeleteRecord(_ context.Context, _, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("delete %s", id)
	for h, r := range f.records {
		if r.ID == id {
			delete(f.records, h)
		}
	}
	return nil
}

const tunnelTarget = "tid.cfargotunnel.com"

// domainsDeployer returns a Deployer with a tunnel config on disk, DNS
// management backed by the returned fake, and two deployed apps: "hello"
// (oak.toml domain misesnag.app) and "other" (oak.toml domain other.com).
// On macOS and CI the cloudflared restart fails with tunnel.ErrRestart, which
// the domain code must tolerate exactly like deploy does.
func domainsDeployer(t *testing.T, zones ...string) (*Deployer, *fakeDNS, string) {
	t.Helper()
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	tunnelConfig := filepath.Join(t.TempDir(), "config.yml")
	d.Domain = "example.com"
	d.TunnelID = "tid"
	d.TunnelConfig = tunnelConfig
	dns := newFakeDNS(zones...)
	d.DNS = dns

	for app, domain := range map[string]string{"hello": "misesnag.app", "other": "other.com"} {
		cfg := baseConfig(app)
		cfg.Services = []appconfig.Service{{InternalPort: 8080}}
		cfg.Domains = []string{domain}
		if _, err := d.Deploy(context.Background(), cfg, "img:1", nil); err != nil {
			t.Fatalf("deploy %s: %v", app, err)
		}
	}
	return d, dns, tunnelConfig
}

func readTunnel(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read tunnel config: %v", err)
	}
	return string(raw)
}

func TestListDomainsReportsDefaultOakTomlAndPanel(t *testing.T) {
	d, dns, _ := domainsDeployer(t, "misesnag.app", "extra.io")
	dns.put("misesnag.app", tunnelTarget, cfdns.ManagedComment, "r1")
	if err := d.Store.AddAppDomain("hello", "extra.io"); err != nil {
		t.Fatalf("add: %v", err)
	}

	got, err := d.ListDomains(context.Background(), "hello")
	if err != nil {
		t.Fatalf("ListDomains: %v", err)
	}
	type row struct{ host, source, url, status string }
	want := []row{
		{"hello.example.com", "default", "https://hello.example.com", "wildcard"},
		{"misesnag.app", "oak.toml", "https://misesnag.app", "ok"},
		{"extra.io", "panel", "https://extra.io", "missing"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		if g.Hostname != w.host || g.Source != w.source || g.URL != w.url || g.DNS.Status != w.status {
			t.Errorf("row %d = %+v; want %+v", i, g, w)
		}
	}
	for _, c := range dns.callLog() {
		if strings.Contains(c, "hello.example.com") {
			t.Errorf("default hostname triggered an API call: %q", c)
		}
	}
}

func TestListDomainsUnknownApp(t *testing.T) {
	d, _, _ := domainsDeployer(t)
	if _, err := d.ListDomains(context.Background(), "ghost"); !errors.Is(err, ErrAppNotFound) {
		t.Fatalf("err = %v; want ErrAppNotFound", err)
	}
}

func TestDNSStatusMapping(t *testing.T) {
	ctx := context.Background()
	t.Run("missing", func(t *testing.T) {
		d, _, _ := domainsDeployer(t, "foo.com")
		if got := d.dnsStatus(ctx, "foo.com"); got.Status != "missing" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("ok managed", func(t *testing.T) {
		d, dns, _ := domainsDeployer(t, "foo.com")
		dns.put("foo.com", "TID.cfargotunnel.com", cfdns.ManagedComment, "r1")
		got := d.dnsStatus(ctx, "foo.com")
		if got.Status != "ok" || !got.Managed || got.Target != "TID.cfargotunnel.com" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("elsewhere unmanaged A record", func(t *testing.T) {
		d, dns, _ := domainsDeployer(t, "foo.com")
		dns.records["foo.com"] = &cfdns.Record{ID: "r1", Type: "A", Name: "foo.com", Content: "1.2.3.4"}
		got := d.dnsStatus(ctx, "foo.com")
		if got.Status != "elsewhere" || got.Managed || got.Target != "1.2.3.4" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("elsewhere CNAME to another tunnel", func(t *testing.T) {
		d, dns, _ := domainsDeployer(t, "foo.com")
		dns.put("foo.com", "other.cfargotunnel.com", "", "r1")
		if got := d.dnsStatus(ctx, "foo.com"); got.Status != "elsewhere" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("no_zone", func(t *testing.T) {
		d, _, _ := domainsDeployer(t)
		got := d.dnsStatus(ctx, "foo.com")
		if got.Status != "no_zone" || !strings.Contains(got.Detail, "CNAME foo.com") || !strings.Contains(got.Detail, tunnelTarget) {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("unknown on zone API error", func(t *testing.T) {
		d, dns, _ := domainsDeployer(t, "foo.com")
		dns.zoneErr = errors.New("boom")
		got := d.dnsStatus(ctx, "foo.com")
		if got.Status != "unknown" || !strings.Contains(got.Detail, "boom") {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("unknown on record API error", func(t *testing.T) {
		d, dns, _ := domainsDeployer(t, "foo.com")
		dns.getErr = errors.New("boom")
		got := d.dnsStatus(ctx, "foo.com")
		if got.Status != "unknown" || !strings.Contains(got.Detail, "boom") {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("wildcard with no record", func(t *testing.T) {
		d, _, _ := domainsDeployer(t, "example.com")
		if got := d.dnsStatus(ctx, "x.example.com"); got.Status != "wildcard" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("wildcard with no zone", func(t *testing.T) {
		d, _, _ := domainsDeployer(t)
		if got := d.dnsStatus(ctx, "x.example.com"); got.Status != "wildcard" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("DNS off under domain", func(t *testing.T) {
		d, _, _ := domainsDeployer(t)
		d.DNS = nil
		if got := d.dnsStatus(ctx, "x.example.com"); got.Status != "wildcard" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("DNS off manual instructions", func(t *testing.T) {
		d, _, _ := domainsDeployer(t)
		d.DNS = nil
		got := d.dnsStatus(ctx, "foo.com")
		want := "DNS management is off: create a CNAME foo.com → " + tunnelTarget + " (proxied)"
		if got.Status != "unknown" || got.Detail != want {
			t.Fatalf("got %+v; want detail %q", got, want)
		}
	})
}

func TestAddDomainRejections(t *testing.T) {
	ctx := context.Background()
	d, dns, _ := domainsDeployer(t, "foo.com")
	d.StaticRoutes = []tunnel.Route{{Hostname: "panel.example.com", Service: "http://127.0.0.1:1"}}
	if err := d.Store.AddAppDomain("other", "taken.io"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	cases := []struct {
		name string
		app  string
		host string
		want error
	}{
		{"invalid", "hello", "not a host!", ErrInvalidHostname},
		{"single label", "hello", "localhost", ErrInvalidHostname},
		{"unknown app", "ghost", "foo.com", ErrAppNotFound},
		{"api hostname", "hello", "oakberryio.example.com", ErrHostnameReserved},
		{"static route", "hello", "panel.example.com", ErrHostnameReserved},
		{"other app default", "hello", "other.example.com", ErrHostnameReserved},
		{"own default", "hello", "hello.example.com", ErrHostnameTaken},
		{"own oak.toml", "hello", "misesnag.app", ErrHostnameTaken},
		{"other app oak.toml", "hello", "other.com", ErrHostnameTaken},
		{"other app panel", "hello", "taken.io", ErrHostnameTaken},
		{"own panel again", "other", "taken.io", ErrHostnameTaken},
		{"case folded", "hello", "OTHER.com", ErrHostnameTaken},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := d.AddDomain(ctx, c.app, c.host); !errors.Is(err, c.want) {
				t.Fatalf("err = %v; want %v", err, c.want)
			}
		})
	}
	if got := dns.callLog(); len(got) != 0 {
		t.Fatalf("rejected adds touched DNS: %v", got)
	}
	if hosts, _ := d.Store.AppDomains("hello"); len(hosts) != 0 {
		t.Fatalf("rejected adds left rows: %v", hosts)
	}
}

func TestAddDomainRoutesAndCreatesManagedCNAME(t *testing.T) {
	d, dns, tunnelConfig := domainsDeployer(t, "foo.com")

	info, err := d.AddDomain(context.Background(), "hello", "Foo.com")
	if err != nil {
		t.Fatalf("AddDomain: %v", err)
	}
	if info.Hostname != "foo.com" || info.Source != "panel" || info.URL != "https://foo.com" {
		t.Fatalf("info = %+v", info)
	}
	if info.DNS.Status != "ok" || !info.DNS.Managed || info.DNS.Target != tunnelTarget {
		t.Fatalf("dns = %+v", info.DNS)
	}
	creates := 0
	for _, c := range dns.callLog() {
		if strings.HasPrefix(c, "create ") {
			creates++
			if c != "create foo.com "+tunnelTarget {
				t.Errorf("create call = %q", c)
			}
		}
	}
	if creates != 1 {
		t.Fatalf("creates = %d; calls %v", creates, dns.callLog())
	}
	if r := dns.records["foo.com"]; r == nil || !r.Managed() {
		t.Fatalf("record = %+v; want managed", r)
	}
	if cfg := readTunnel(t, tunnelConfig); !strings.Contains(cfg, "hostname: foo.com") {
		t.Fatalf("tunnel config lacks foo.com:\n%s", cfg)
	}
}

func TestAddDomainNeverReplacesExistingRecord(t *testing.T) {
	d, dns, _ := domainsDeployer(t, "foo.com")
	dns.records["foo.com"] = &cfdns.Record{ID: "r1", Type: "A", Name: "foo.com", Content: "1.2.3.4"}

	info, err := d.AddDomain(context.Background(), "hello", "foo.com")
	if err != nil {
		t.Fatalf("AddDomain: %v", err)
	}
	if info.DNS.Status != "elsewhere" || info.DNS.Target != "1.2.3.4" {
		t.Fatalf("dns = %+v; want elsewhere 1.2.3.4", info.DNS)
	}
	for _, c := range dns.callLog() {
		if strings.HasPrefix(c, "create ") || strings.HasPrefix(c, "replace ") || strings.HasPrefix(c, "delete ") {
			t.Fatalf("wrote to an existing record: %v", dns.callLog())
		}
	}
	if r := dns.records["foo.com"]; r.Content != "1.2.3.4" {
		t.Fatalf("record changed: %+v", r)
	}
}

func TestAddDomainDNSFailureStillAddsDomain(t *testing.T) {
	d, dns, tunnelConfig := domainsDeployer(t, "foo.com")
	dns.createErr = errors.New("cloudflare is down")

	info, err := d.AddDomain(context.Background(), "hello", "foo.com")
	if err != nil {
		t.Fatalf("AddDomain returned an error for a DNS failure: %v", err)
	}
	if !strings.Contains(info.DNS.Detail, "cloudflare is down") {
		t.Fatalf("detail = %q; want the DNS error", info.DNS.Detail)
	}
	if hosts, _ := d.Store.AppDomains("hello"); len(hosts) != 1 {
		t.Fatalf("domain not stored: %v", hosts)
	}
	if !strings.Contains(readTunnel(t, tunnelConfig), "hostname: foo.com") {
		t.Fatal("route missing")
	}
}

func TestAddDomainSkipsDNSUnderDefaultDomain(t *testing.T) {
	d, dns, _ := domainsDeployer(t, "example.com")
	info, err := d.AddDomain(context.Background(), "hello", "shop.example.com")
	if err != nil {
		t.Fatalf("AddDomain: %v", err)
	}
	if info.DNS.Status != "wildcard" {
		t.Fatalf("dns = %+v", info.DNS)
	}
	for _, c := range dns.callLog() {
		if strings.HasPrefix(c, "create ") {
			t.Fatalf("created a record under the wildcard domain: %v", dns.callLog())
		}
	}
}

func TestAddDomainWithoutDNSManagementOnlyRoutes(t *testing.T) {
	d, _, tunnelConfig := domainsDeployer(t)
	d.DNS = nil
	info, err := d.AddDomain(context.Background(), "hello", "foo.com")
	if err != nil {
		t.Fatalf("AddDomain: %v", err)
	}
	if info.DNS.Status != "unknown" || !strings.Contains(info.DNS.Detail, "CNAME foo.com") {
		t.Fatalf("dns = %+v", info.DNS)
	}
	if !strings.Contains(readTunnel(t, tunnelConfig), "hostname: foo.com") {
		t.Fatal("route missing")
	}
}

func TestRemoveDomain(t *testing.T) {
	ctx := context.Background()

	t.Run("oak.toml and default hosts are refused", func(t *testing.T) {
		d, _, _ := domainsDeployer(t)
		for _, h := range []string{"misesnag.app", "hello.example.com"} {
			if _, err := d.RemoveDomain(ctx, "hello", h); !errors.Is(err, ErrNotPanelDomain) {
				t.Fatalf("%s: err = %v; want ErrNotPanelDomain", h, err)
			}
		}
	})
	t.Run("unknown host or app", func(t *testing.T) {
		d, _, _ := domainsDeployer(t)
		if _, err := d.RemoveDomain(ctx, "hello", "nope.com"); !errors.Is(err, ErrDomainNotFound) {
			t.Fatalf("err = %v; want ErrDomainNotFound", err)
		}
		if _, err := d.RemoveDomain(ctx, "ghost", "nope.com"); !errors.Is(err, ErrAppNotFound) {
			t.Fatalf("err = %v; want ErrAppNotFound", err)
		}
	})
	t.Run("deletes managed record pointing at the tunnel", func(t *testing.T) {
		d, dns, tunnelConfig := domainsDeployer(t, "foo.com")
		if _, err := d.AddDomain(ctx, "hello", "foo.com"); err != nil {
			t.Fatalf("add: %v", err)
		}
		info, err := d.RemoveDomain(ctx, "hello", "foo.com")
		if err != nil {
			t.Fatalf("RemoveDomain: %v", err)
		}
		if info.DNS.Detail != "DNS record deleted" {
			t.Fatalf("detail = %q", info.DNS.Detail)
		}
		if _, ok := dns.records["foo.com"]; ok {
			t.Fatal("record still exists")
		}
		if hosts, _ := d.Store.AppDomains("hello"); len(hosts) != 0 {
			t.Fatalf("row remains: %v", hosts)
		}
		if strings.Contains(readTunnel(t, tunnelConfig), "foo.com") {
			t.Fatal("route remains in tunnel config")
		}
	})
	t.Run("leaves an unmanaged record", func(t *testing.T) {
		d, dns, _ := domainsDeployer(t, "foo.com")
		if err := d.Store.AddAppDomain("hello", "foo.com"); err != nil {
			t.Fatalf("seed: %v", err)
		}
		dns.put("foo.com", tunnelTarget, "", "r1") // right target, but not oak's
		info, err := d.RemoveDomain(ctx, "hello", "foo.com")
		if err != nil {
			t.Fatalf("RemoveDomain: %v", err)
		}
		if !strings.Contains(info.DNS.Detail, "left in place: not created by oak") {
			t.Fatalf("detail = %q", info.DNS.Detail)
		}
		if _, ok := dns.records["foo.com"]; !ok {
			t.Fatal("unmanaged record was deleted")
		}
	})
	t.Run("leaves a managed record that points elsewhere", func(t *testing.T) {
		d, dns, _ := domainsDeployer(t, "foo.com")
		if err := d.Store.AddAppDomain("hello", "foo.com"); err != nil {
			t.Fatalf("seed: %v", err)
		}
		dns.put("foo.com", "someone-else.example.net", cfdns.ManagedComment, "r1")
		info, err := d.RemoveDomain(ctx, "hello", "foo.com")
		if err != nil {
			t.Fatalf("RemoveDomain: %v", err)
		}
		if !strings.Contains(info.DNS.Detail, "left in place") {
			t.Fatalf("detail = %q", info.DNS.Detail)
		}
		if _, ok := dns.records["foo.com"]; !ok {
			t.Fatal("record pointing elsewhere was deleted")
		}
	})
	t.Run("DNS failure is reported not returned", func(t *testing.T) {
		d, dns, _ := domainsDeployer(t, "foo.com")
		if err := d.Store.AddAppDomain("hello", "foo.com"); err != nil {
			t.Fatalf("seed: %v", err)
		}
		dns.getErr = errors.New("cloudflare is down")
		info, err := d.RemoveDomain(ctx, "hello", "foo.com")
		if err != nil {
			t.Fatalf("RemoveDomain: %v", err)
		}
		if !strings.Contains(info.DNS.Detail, "cloudflare is down") {
			t.Fatalf("detail = %q", info.DNS.Detail)
		}
		if hosts, _ := d.Store.AppDomains("hello"); len(hosts) != 0 {
			t.Fatalf("row remains: %v", hosts)
		}
	})
}

func TestPointDNS(t *testing.T) {
	ctx := context.Background()
	other := &cfdns.Record{ID: "r1", Type: "A", Name: "foo.com", Content: "1.2.3.4"}

	t.Run("elsewhere without replace is refused and writes nothing", func(t *testing.T) {
		d, dns, _ := domainsDeployer(t, "foo.com")
		_ = d.Store.AddAppDomain("hello", "foo.com")
		dns.records["foo.com"] = other
		_, err := d.PointDNS(ctx, "hello", "foo.com", false)
		if !errors.Is(err, ErrRecordElsewhere) || !strings.Contains(err.Error(), "1.2.3.4") {
			t.Fatalf("err = %v; want ErrRecordElsewhere naming 1.2.3.4", err)
		}
		for _, c := range dns.callLog() {
			if strings.HasPrefix(c, "create ") || strings.HasPrefix(c, "replace ") || strings.HasPrefix(c, "delete ") {
				t.Fatalf("wrote despite replace=false: %v", dns.callLog())
			}
		}
	})
	t.Run("replace takes the record over", func(t *testing.T) {
		d, dns, _ := domainsDeployer(t, "foo.com")
		_ = d.Store.AddAppDomain("hello", "foo.com")
		dns.records["foo.com"] = other
		info, err := d.PointDNS(ctx, "hello", "foo.com", true)
		if err != nil {
			t.Fatalf("PointDNS: %v", err)
		}
		n := 0
		for _, c := range dns.callLog() {
			if strings.HasPrefix(c, "replace ") {
				n++
			}
		}
		if n != 1 || info.DNS.Status != "ok" {
			t.Fatalf("replaces = %d, dns = %+v", n, info.DNS)
		}
	})
	t.Run("missing is created", func(t *testing.T) {
		d, dns, _ := domainsDeployer(t, "foo.com")
		_ = d.Store.AddAppDomain("hello", "foo.com")
		info, err := d.PointDNS(ctx, "hello", "foo.com", false)
		if err != nil || info.DNS.Status != "ok" {
			t.Fatalf("info = %+v, err = %v", info, err)
		}
		if r := dns.records["foo.com"]; r == nil || !r.Managed() {
			t.Fatalf("record = %+v", r)
		}
	})
	t.Run("already ok is a no-op", func(t *testing.T) {
		d, dns, _ := domainsDeployer(t, "foo.com")
		_ = d.Store.AddAppDomain("hello", "foo.com")
		dns.put("foo.com", tunnelTarget, "", "r1")
		if _, err := d.PointDNS(ctx, "hello", "foo.com", true); err != nil {
			t.Fatalf("PointDNS: %v", err)
		}
		for _, c := range dns.callLog() {
			if strings.HasPrefix(c, "create ") || strings.HasPrefix(c, "replace ") {
				t.Fatalf("rewrote an already-correct record: %v", dns.callLog())
			}
		}
	})
	t.Run("oak.toml domains are allowed", func(t *testing.T) {
		d, dns, _ := domainsDeployer(t, "misesnag.app")
		if _, err := d.PointDNS(ctx, "hello", "misesnag.app", false); err != nil {
			t.Fatalf("PointDNS: %v", err)
		}
		if _, ok := dns.records["misesnag.app"]; !ok {
			t.Fatal("record not created")
		}
	})
	t.Run("no zone is a status not an error", func(t *testing.T) {
		d, _, _ := domainsDeployer(t)
		_ = d.Store.AddAppDomain("hello", "foo.com")
		info, err := d.PointDNS(ctx, "hello", "foo.com", false)
		if err != nil || info.DNS.Status != "no_zone" {
			t.Fatalf("info = %+v, err = %v", info, err)
		}
	})
	t.Run("DNS off", func(t *testing.T) {
		d, _, _ := domainsDeployer(t)
		d.DNS = nil
		if _, err := d.PointDNS(ctx, "hello", "misesnag.app", false); !errors.Is(err, ErrDNSDisabled) {
			t.Fatalf("err = %v; want ErrDNSDisabled", err)
		}
	})
	t.Run("tunnel not configured", func(t *testing.T) {
		d, _, _ := domainsDeployer(t)
		d.TunnelID = ""
		if _, err := d.PointDNS(ctx, "hello", "misesnag.app", false); !errors.Is(err, ErrDNSDisabled) {
			t.Fatalf("err = %v; want ErrDNSDisabled", err)
		}
	})
	t.Run("default hostname", func(t *testing.T) {
		d, _, _ := domainsDeployer(t)
		if _, err := d.PointDNS(ctx, "hello", "hello.example.com", false); !errors.Is(err, ErrHostnameReserved) {
			t.Fatalf("err = %v; want ErrHostnameReserved", err)
		}
	})
	t.Run("not the app's host", func(t *testing.T) {
		d, _, _ := domainsDeployer(t)
		if _, err := d.PointDNS(ctx, "hello", "other.com", false); !errors.Is(err, ErrDomainNotFound) {
			t.Fatalf("err = %v; want ErrDomainNotFound", err)
		}
	})
}

func TestDestroyRemovesAppDomainsButNotDNS(t *testing.T) {
	d, dns, tunnelConfig := domainsDeployer(t, "foo.com")
	if _, err := d.AddDomain(context.Background(), "hello", "foo.com"); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := d.Destroy(context.Background(), "hello"); err != nil {
		t.Fatalf("destroy: %v", err)
	}
	all, err := d.Store.AllAppDomains()
	if err != nil || len(all) != 0 {
		t.Fatalf("domains after destroy = %v, %v", all, err)
	}
	if _, ok := dns.records["foo.com"]; !ok {
		t.Fatal("destroy deleted the DNS record")
	}
	if strings.Contains(readTunnel(t, tunnelConfig), "foo.com") {
		t.Fatal("route remains after destroy")
	}
}

func TestApplyTunnelDedupesPanelDomainsAcrossMachines(t *testing.T) {
	d, _, tunnelConfig := domainsDeployer(t)
	if err := d.Store.AddAppDomain("hello", "foo.com"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// Two running machines for one app, as during a rolling deploy.
	ms, _ := d.Store.MachinesForApp("hello")
	if len(ms) != 1 {
		t.Fatalf("machines = %v", ms)
	}
	id, err := d.Store.AllocAndInsertMachine("hello-second", "hello", ms[0].ReleaseID, "tap-second", 0)
	if err != nil {
		t.Fatalf("second machine: %v", err)
	}
	if err := d.Store.SetMachineState("hello-second", "running", 4242); err != nil {
		t.Fatalf("state: %v (ip %s)", err, id)
	}
	if err := d.applyTunnel(context.Background()); err != nil && !errors.Is(err, tunnel.ErrRestart) {
		t.Fatalf("applyTunnel: %v", err)
	}
	if n := strings.Count(readTunnel(t, tunnelConfig), "hostname: foo.com"); n != 1 {
		t.Fatalf("foo.com routed %d times; want once", n)
	}
}
