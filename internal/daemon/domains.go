package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/iagocavalcante/oakberryio/internal/appconfig"
	"github.com/iagocavalcante/oakberryio/internal/cfdns"
	"github.com/iagocavalcante/oakberryio/internal/store"
	"github.com/iagocavalcante/oakberryio/internal/tunnel"
)

// DNSClient is the subset of *cfdns.Client the daemon uses, so tests can
// substitute a fake.
type DNSClient interface {
	FindZone(ctx context.Context, host string) (cfdns.Zone, error)
	GetRecord(ctx context.Context, zoneID, host string) (*cfdns.Record, error)
	CreateCNAME(ctx context.Context, zoneID, host, target string) (cfdns.Record, error)
	ReplaceRecord(ctx context.Context, zoneID, recordID, host, target string) (cfdns.Record, error)
	DeleteRecord(ctx context.Context, zoneID, recordID string) error
}

// Domain sources: where a hostname an app serves comes from. Only "panel"
// domains can be removed through the API; the others are owned by the code
// (default) or by the app's oak.toml (next deploy would restore them).
const (
	sourceDefault = "default"
	sourceOakToml = "oak.toml"
	sourcePanel   = "panel"
)

// dnsLookupTimeout bounds each Cloudflare call so a slow API never stalls a
// request for long.
const dnsLookupTimeout = 5 * time.Second

// DNSStatus describes how a hostname's DNS relates to this box's tunnel. See
// the design doc for the vocabulary: ok, wildcard, missing, elsewhere,
// no_zone, unknown.
type DNSStatus struct {
	Status  string `json:"status"`
	Target  string `json:"target,omitempty"`
	Managed bool   `json:"managed"`
	Detail  string `json:"detail,omitempty"`
}

// DomainInfo is one hostname an app serves.
type DomainInfo struct {
	Hostname string    `json:"hostname"`
	URL      string    `json:"url"`
	Source   string    `json:"source"`
	DNS      DNSStatus `json:"dns"`
}

// Errors returned by the domain operations. They are wrapped with the
// specific hostname or app; the API maps them to statuses with errors.Is.
var (
	ErrAppNotFound      = errors.New("app not found")
	ErrInvalidHostname  = errors.New("invalid hostname")
	ErrHostnameReserved = errors.New("hostname is reserved")
	ErrHostnameTaken    = errors.New("hostname is served by another app")
	ErrDomainNotFound   = errors.New("hostname is not one of this app's domains")
	ErrNotPanelDomain   = errors.New("only domains added in the panel can be removed here")
	ErrRecordElsewhere  = errors.New("record points elsewhere; pass replace to take it over")
	ErrDNSDisabled      = errors.New("DNS management is not configured")
)

// tunnelTarget is the CNAME content that routes a hostname to this box's
// tunnel, or "" when the tunnel isn't configured.
func (d *Deployer) tunnelTarget() string {
	if d.TunnelID == "" {
		return ""
	}
	return d.TunnelID + ".cfargotunnel.com"
}

// defaultHostname is the hostname every app gets under the box's domain.
func (d *Deployer) defaultHostname(app string) string {
	return app + "." + d.Domain
}

// underDomain reports whether host is the box's domain or below it, which
// the wildcard record already covers.
func (d *Deployer) underDomain(host string) bool {
	return d.Domain != "" && (host == d.Domain || strings.HasSuffix(host, "."+d.Domain))
}

// appHostnames lists every hostname app serves, in order: the default one,
// its oak.toml domains, then its panel-added domains. It makes no DNS
// lookups. ErrAppNotFound if the app doesn't exist.
func (d *Deployer) appHostnames(app string) ([]DomainInfo, error) {
	cfg, err := d.appConfig(app)
	if err != nil {
		if errors.Is(err, store.ErrAppNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrAppNotFound, app)
		}
		return nil, err
	}
	panel, err := d.Store.AppDomains(app)
	if err != nil {
		return nil, err
	}

	var out []DomainInfo
	add := func(host, source string) {
		out = append(out, DomainInfo{Hostname: host, URL: "https://" + host, Source: source})
	}
	if d.Domain != "" {
		add(d.defaultHostname(app), sourceDefault)
	}
	for _, h := range cfg.Domains {
		add(h, sourceOakToml)
	}
	for _, h := range panel {
		add(h, sourcePanel)
	}
	return out, nil
}

// customDomainCount is how many custom domains app serves: its oak.toml
// domains plus its panel-added ones (the default hostname is not counted).
func (d *Deployer) customDomainCount(app string) (int, error) {
	cfg, err := d.appConfig(app)
	if err != nil {
		return 0, err
	}
	panel, err := d.Store.AppDomains(app)
	if err != nil {
		return 0, err
	}
	return len(cfg.Domains) + len(panel), nil
}

// findHostname returns app's entry for host (already lowercased).
func findHostname(hosts []DomainInfo, host string) (DomainInfo, bool) {
	for _, h := range hosts {
		if h.Hostname == host {
			return h, true
		}
	}
	return DomainInfo{}, false
}

// ListDomains returns every hostname app serves with its live DNS status.
// Lookups run concurrently; results keep appHostnames' order. The default
// hostname is covered by the wildcard record and never costs an API call.
func (d *Deployer) ListDomains(ctx context.Context, app string) ([]DomainInfo, error) {
	hosts, err := d.appHostnames(app)
	if err != nil {
		return nil, err
	}
	var wg sync.WaitGroup
	for i := range hosts {
		if hosts[i].Source == sourceDefault {
			hosts[i].DNS = DNSStatus{Status: "wildcard"}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			hosts[i].DNS = d.dnsStatus(ctx, hosts[i].Hostname)
		}()
	}
	wg.Wait()
	return hosts, nil
}

// manualDetail tells the operator which record to create by hand.
func (d *Deployer) manualDetail(host string) string {
	if target := d.tunnelTarget(); target != "" {
		return fmt.Sprintf("DNS management is off: create a CNAME %s → %s (proxied)", host, target)
	}
	return "DNS management is off and the tunnel is not configured"
}

// classify turns an existing record into a status: ok when it is a CNAME to
// this box's tunnel, elsewhere otherwise.
func (d *Deployer) classify(rec *cfdns.Record) DNSStatus {
	st := DNSStatus{Status: "elsewhere", Target: rec.Content, Managed: rec.Managed()}
	if rec.Type == "CNAME" && strings.EqualFold(rec.Content, d.tunnelTarget()) {
		st.Status = "ok"
	}
	return st
}

// dnsStatus computes host's DNS status live. Names under the box's domain
// are covered by the wildcard record, so "no zone" and "no record" are fine
// there. Each Cloudflare call gets its own timeout.
func (d *Deployer) dnsStatus(ctx context.Context, host string) DNSStatus {
	wildcardOr := func(otherwise DNSStatus) DNSStatus {
		if d.underDomain(host) {
			return DNSStatus{Status: "wildcard"}
		}
		return otherwise
	}
	if d.DNS == nil || d.tunnelTarget() == "" {
		return wildcardOr(DNSStatus{Status: "unknown", Detail: d.manualDetail(host)})
	}

	zctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	zone, err := d.DNS.FindZone(zctx, host)
	cancel()
	if errors.Is(err, cfdns.ErrNoZone) {
		return wildcardOr(DNSStatus{Status: "no_zone", Detail: d.manualDetail(host)})
	}
	if err != nil {
		return DNSStatus{Status: "unknown", Detail: err.Error()}
	}

	rctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	rec, err := d.DNS.GetRecord(rctx, zone.ID, host)
	cancel()
	if err != nil {
		return DNSStatus{Status: "unknown", Detail: err.Error()}
	}
	if rec == nil {
		return wildcardOr(DNSStatus{Status: "missing"})
	}
	return d.classify(rec)
}

// applyTunnelTolerant re-applies the tunnel config like Deploy and Destroy
// do: a cloudflared restart failure (tunnel.ErrRestart) means the config is
// on disk but not reloaded, which must not fail the operation, so it is
// logged and swallowed. Any other error is returned.
func (d *Deployer) applyTunnelTolerant(ctx context.Context, what string) error {
	if err := d.applyTunnel(ctx); err != nil {
		if errors.Is(err, tunnel.ErrRestart) {
			log.Printf("oakd: tunnel restart failed after %s: %v", what, err)
			return nil
		}
		return fmt.Errorf("apply tunnel config: %w", err)
	}
	return nil
}

// checkHostnameFree enforces the rules for adding host to app: not reserved
// and not served by another app. appHosts is app's own hostname list.
func (d *Deployer) checkHostnameFree(app, host string, appHosts []DomainInfo) error {
	if _, mine := findHostname(appHosts, host); mine {
		return fmt.Errorf("%w: %s is already served by this app", ErrHostnameTaken, host)
	}

	// App routes come before static routes in the cloudflared config, so
	// without these checks an app domain could take over the panel's traffic
	// or shadow another app's default hostname.
	apps, err := d.Store.Apps()
	if err != nil {
		return err
	}
	if d.Domain != "" && host == "oakberryio."+d.Domain {
		return fmt.Errorf("%w: %s is oak's API hostname", ErrHostnameReserved, host)
	}
	for _, r := range d.StaticRoutes {
		if r.Hostname == host {
			return fmt.Errorf("%w: %s is a static route", ErrHostnameReserved, host)
		}
	}
	for _, other := range apps {
		if other == app {
			continue
		}
		if d.Domain != "" && host == d.defaultHostname(other) {
			return fmt.Errorf("%w: %s is the default hostname of %s", ErrHostnameReserved, host, other)
		}
	}

	panel, err := d.Store.AllAppDomains()
	if err != nil {
		return err
	}
	if owner, ok := panel[host]; ok {
		return fmt.Errorf("%w: %s is used by %s", ErrHostnameTaken, host, owner)
	}
	for _, other := range apps {
		if other == app {
			continue
		}
		cfg, err := d.appConfig(other)
		if err != nil {
			return err
		}
		for _, h := range cfg.Domains {
			if h == host {
				return fmt.Errorf("%w: %s is used by %s", ErrHostnameTaken, host, other)
			}
		}
	}
	return nil
}

// AddDomain adds host as a panel domain of app: it validates and reserves the
// hostname, records it, routes it through the tunnel and, when DNS management
// is on, creates the Cloudflare record if there is none. It never replaces an
// existing record. A DNS failure is reported in the result's DNS.Detail, not
// as an error: the route is already live.
func (d *Deployer) AddDomain(ctx context.Context, app, host string) (DomainInfo, error) {
	host = strings.ToLower(host)
	if !appconfig.ValidDomain(host) {
		return DomainInfo{}, fmt.Errorf("%w: %q", ErrInvalidHostname, host)
	}
	appHosts, err := d.appHostnames(app)
	if err != nil {
		return DomainInfo{}, err
	}
	if err := d.checkHostnameFree(app, host, appHosts); err != nil {
		return DomainInfo{}, err
	}

	if err := d.Store.AddAppDomain(app, host); err != nil {
		if errors.Is(err, store.ErrDomainTaken) {
			return DomainInfo{}, fmt.Errorf("%w: %s", ErrHostnameTaken, host)
		}
		return DomainInfo{}, err
	}
	if err := d.applyTunnelTolerant(ctx, "adding domain "+host); err != nil {
		// The route could not be written: undo the row so the store and the
		// tunnel config agree.
		if _, rbErr := d.Store.RemoveAppDomain(app, host); rbErr != nil {
			log.Printf("oakd: roll back domain %s for %s: %v", host, app, rbErr)
		}
		if rbErr := d.applyTunnelTolerant(ctx, "rolling back domain "+host); rbErr != nil {
			log.Printf("oakd: re-apply tunnel after rolling back %s: %v", host, rbErr)
		}
		return DomainInfo{}, err
	}

	createErr := d.ensureRecord(ctx, host)
	info := DomainInfo{Hostname: host, URL: "https://" + host, Source: sourcePanel, DNS: d.dnsStatus(ctx, host)}
	if createErr != nil {
		info.DNS.Detail = "creating the DNS record failed: " + createErr.Error()
	}
	return info, nil
}

// ensureRecord creates host's managed CNAME if DNS management is on, the
// host is outside the wildcard, its zone is in the account and no record
// exists. It never replaces anything. Cases that need no record (or can't
// have one, like no zone) return nil: dnsStatus reports them.
func (d *Deployer) ensureRecord(ctx context.Context, host string) error {
	target := d.tunnelTarget()
	if d.DNS == nil || target == "" || d.underDomain(host) {
		return nil
	}
	zctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	zone, err := d.DNS.FindZone(zctx, host)
	cancel()
	if errors.Is(err, cfdns.ErrNoZone) {
		return nil
	}
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	rec, err := d.DNS.GetRecord(rctx, zone.ID, host)
	cancel()
	if err != nil {
		return err
	}
	if rec != nil {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	defer cancel()
	_, err = d.DNS.CreateCNAME(cctx, zone.ID, host, target)
	return err
}

// RemoveDomain removes a panel domain from app: drops the row, re-applies the
// tunnel and then deletes the DNS record, but only if oak created it (managed
// comment) and it still points at this box's tunnel. DNS outcomes go in
// DNS.Detail; they never fail the removal. oak.toml and default hostnames are
// refused with ErrNotPanelDomain.
func (d *Deployer) RemoveDomain(ctx context.Context, app, host string) (DomainInfo, error) {
	host = strings.ToLower(host)
	appHosts, err := d.appHostnames(app)
	if err != nil {
		return DomainInfo{}, err
	}
	entry, ok := findHostname(appHosts, host)
	if !ok {
		return DomainInfo{}, fmt.Errorf("%w: %s", ErrDomainNotFound, host)
	}
	if entry.Source != sourcePanel {
		return DomainInfo{}, fmt.Errorf("%w: %s comes from %s", ErrNotPanelDomain, host, entry.Source)
	}

	if _, err := d.Store.RemoveAppDomain(app, host); err != nil {
		return DomainInfo{}, err
	}
	if err := d.applyTunnelTolerant(ctx, "removing domain "+host); err != nil {
		// Keep the store and the tunnel config in agreement, and leave DNS
		// alone: the route is still live.
		if addErr := d.Store.AddAppDomain(app, host); addErr != nil {
			log.Printf("oakd: roll back removal of %s for %s: %v", host, app, addErr)
		}
		return DomainInfo{}, err
	}

	entry.DNS = d.removeRecord(ctx, host)
	return entry, nil
}

// removeRecord deletes host's record if it is safe to (managed and pointing
// at this box's tunnel) and describes what happened.
func (d *Deployer) removeRecord(ctx context.Context, host string) DNSStatus {
	target := d.tunnelTarget()
	if d.DNS == nil || target == "" {
		return DNSStatus{Status: "unknown", Detail: "DNS management is off: delete the record for " + host + " yourself if it is no longer needed"}
	}
	fail := func(err error) DNSStatus { return DNSStatus{Status: "unknown", Detail: err.Error()} }

	zctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	zone, err := d.DNS.FindZone(zctx, host)
	cancel()
	if errors.Is(err, cfdns.ErrNoZone) {
		return DNSStatus{Status: "no_zone"}
	}
	if err != nil {
		return fail(err)
	}
	rctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	rec, err := d.DNS.GetRecord(rctx, zone.ID, host)
	cancel()
	if err != nil {
		return fail(err)
	}
	if rec == nil {
		return DNSStatus{Status: "missing"}
	}

	st := d.classify(rec)
	switch {
	case !rec.Managed():
		st.Detail = "DNS record left in place: not created by oak"
	case st.Status != "ok":
		st.Detail = "DNS record left in place: it no longer points at this box"
	default:
		dctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
		err := d.DNS.DeleteRecord(dctx, zone.ID, rec.ID)
		cancel()
		if err != nil {
			return fail(err)
		}
		return DNSStatus{Status: "missing", Detail: "DNS record deleted"}
	}
	return st
}

// PointDNS creates host's record, or takes over one pointing elsewhere only
// when replace is true. host must be one of app's custom domains; the default
// hostname is covered by the wildcard record.
func (d *Deployer) PointDNS(ctx context.Context, app, host string, replace bool) (DomainInfo, error) {
	host = strings.ToLower(host)
	target := d.tunnelTarget()
	if d.DNS == nil || target == "" {
		return DomainInfo{}, ErrDNSDisabled
	}
	appHosts, err := d.appHostnames(app)
	if err != nil {
		return DomainInfo{}, err
	}
	entry, ok := findHostname(appHosts, host)
	if !ok {
		return DomainInfo{}, fmt.Errorf("%w: %s", ErrDomainNotFound, host)
	}
	if entry.Source == sourceDefault {
		return DomainInfo{}, fmt.Errorf("%w: %s is covered by the wildcard record", ErrHostnameReserved, host)
	}

	zctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	zone, err := d.DNS.FindZone(zctx, host)
	cancel()
	if errors.Is(err, cfdns.ErrNoZone) {
		entry.DNS = DNSStatus{Status: "no_zone", Detail: d.manualDetail(host)}
		return entry, nil
	}
	if err != nil {
		return DomainInfo{}, fmt.Errorf("find zone for %s: %w", host, err)
	}
	rctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	rec, err := d.DNS.GetRecord(rctx, zone.ID, host)
	cancel()
	if err != nil {
		return DomainInfo{}, fmt.Errorf("look up record for %s: %w", host, err)
	}

	wctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	defer cancel()
	switch {
	case rec == nil:
		if _, err := d.DNS.CreateCNAME(wctx, zone.ID, host, target); err != nil {
			return DomainInfo{}, fmt.Errorf("create record for %s: %w", host, err)
		}
	case d.classify(rec).Status == "ok":
		// Already points here: nothing to write.
	case !replace:
		return DomainInfo{}, fmt.Errorf("%w: %s currently points to %s", ErrRecordElsewhere, host, rec.Content)
	default:
		if _, err := d.DNS.ReplaceRecord(wctx, zone.ID, rec.ID, host, target); err != nil {
			return DomainInfo{}, fmt.Errorf("replace record for %s: %w", host, err)
		}
	}

	entry.DNS = d.dnsStatus(ctx, host)
	return entry, nil
}
