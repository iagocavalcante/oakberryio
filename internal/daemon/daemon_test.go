package daemon

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iagocavalcante/oakberryio/internal/cfdns"
)

// TestNewSkipsInvalidStaticRouteHostname confirms an invalid static-route
// hostname in Config is dropped (logged, not propagated) rather than making
// it into the Deployer's StaticRoutes, mirroring appconfig.Parse's rejection
// of a malformed custom domain.
func TestNewSkipsInvalidStaticRouteHostname(t *testing.T) {
	cfg := Config{
		DataDir: t.TempDir(),
		StaticRoutes: []StaticRoute{
			{Hostname: "not a domain", Service: "http://127.0.0.1:4000"},
			{Hostname: "panel.example.com", Service: "http://127.0.0.1:4001"},
		},
	}

	d, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	if len(d.Deployer.StaticRoutes) != 1 {
		t.Fatalf("StaticRoutes = %+v, want exactly the one valid route", d.Deployer.StaticRoutes)
	}
	if got := d.Deployer.StaticRoutes[0].Hostname; got != "panel.example.com" {
		t.Fatalf("StaticRoutes[0].Hostname = %q, want panel.example.com", got)
	}
}

func newDaemonWithTokenFile(t *testing.T, tokenFile string) *Daemon {
	t.Helper()
	d, err := New(context.Background(), Config{DataDir: t.TempDir(), CloudflareTokenFile: tokenFile})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// TestNewEnablesDNSFromTokenFile: a readable token file turns DNS management
// on, and the token is trimmed (files usually end in a newline).
func TestNewEnablesDNSFromTokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cloudflare.token")
	if err := os.WriteFile(path, []byte("  tok-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := newDaemonWithTokenFile(t, path)
	c, ok := d.Deployer.DNS.(*cfdns.Client)
	if !ok || c.Token != "tok-123" {
		t.Fatalf("Deployer.DNS = %#v; want *cfdns.Client with trimmed token", d.Deployer.DNS)
	}
}

func TestNewWithoutTokenFileLeavesDNSOff(t *testing.T) {
	if d := newDaemonWithTokenFile(t, ""); d.Deployer.DNS != nil {
		t.Fatalf("Deployer.DNS = %#v; want nil", d.Deployer.DNS)
	}
}

// TestNewWithBadTokenFileWarnsAndLeavesDNSOff: a missing or empty token file
// must not stop oakd (it still serves apps); it warns, naming the file but
// never a token, and runs with DNS management off.
func TestNewWithBadTokenFileWarnsAndLeavesDNSOff(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty.token")
	if err := os.WriteFile(empty, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"missing": filepath.Join(t.TempDir(), "absent.token"),
		"empty":   empty,
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			log.SetOutput(&buf)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })

			d := newDaemonWithTokenFile(t, path)
			if d.Deployer.DNS != nil {
				t.Fatalf("Deployer.DNS = %#v; want nil", d.Deployer.DNS)
			}
			if !strings.Contains(buf.String(), path) {
				t.Fatalf("log %q does not name %s", buf.String(), path)
			}
		})
	}
}

func TestApplyDefaultsTunnelUnits(t *testing.T) {
	var c Config
	c.applyDefaults()
	if got := c.TunnelUnits; len(got) != 1 || got[0] != "cloudflared" {
		t.Fatalf("TunnelUnits = %v, want [cloudflared]", got)
	}

	c = Config{TunnelUnits: []string{"oak-cloudflared@1", "oak-cloudflared@2"}}
	c.applyDefaults()
	if got := c.TunnelUnits; len(got) != 2 || got[0] != "oak-cloudflared@1" {
		t.Fatalf("explicit TunnelUnits overwritten: %v", got)
	}
}
