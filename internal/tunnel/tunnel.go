// Package tunnel renders and applies the cloudflared ingress config that
// routes each app's hostname to its running machine.
package tunnel

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// ErrRestart wraps any failure to restart a cloudflared unit after writing a
// new config, so callers can distinguish "config written but cloudflared
// didn't pick it up" (errors.Is(err, ErrRestart)) from a failure to write
// the config at all.
var ErrRestart = errors.New("tunnel: cloudflared restart failed")

// Route is one cloudflared ingress rule: a hostname and the local service it
// proxies to (e.g. "http://10.200.0.5:8080").
type Route struct {
	Hostname string
	Service  string
}

// Render produces cloudflared config.yml content for tunnelID, using
// credsFile as its credentials file, with one ingress rule per route in the
// order given (cloudflared matches ingress rules top to bottom, first match
// wins), followed by the mandatory catch-all rule. Callers are responsible
// for including a route to oak's own API (e.g. "oakberryio.<domain>" ->
// "http://127.0.0.1:<api_port>") in routes if they want it reachable
// remotely; Render itself only templates whatever routes it's given plus
// the catch-all.
func Render(tunnelID, credsFile string, routes []Route) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "tunnel: %s\n", tunnelID)
	fmt.Fprintf(&b, "credentials-file: %s\n", credsFile)
	b.WriteString("ingress:\n")
	for _, r := range routes {
		fmt.Fprintf(&b, "  - hostname: %s\n    service: %s\n", r.Hostname, r.Service)
	}
	b.WriteString("  - service: http_status:404\n")
	return []byte(b.String())
}

// restartUnit restarts one systemd unit and returns once it is back up
// (the oak-cloudflared@ units are Type=notify, so that means connected).
var restartUnit = func(unit string) error {
	return exec.Command("systemctl", "restart", unit).Run()
}

// writeAtomic writes data to path via a temp file + rename, so a concurrent
// reader (cloudflared reloading, or another process) never observes a
// partially written file.
func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return fmt.Errorf("tunnel: write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("tunnel: rename %s to %s: %w", tmp, path, err)
	}
	return nil
}

// Apply atomically writes data to path and restarts each of units, in order
// and one at a time, so they pick up the new config.
//
// The units are replicas: several cloudflared connectors on the same tunnel.
// Restarting them one by one means at least one connector is always
// connected and serving, so a deploy doesn't drop the apps' ingress (a
// single cloudflared restart cuts every connection for ~1s). Each restart
// returns only once that connector has re-registered.
//
// If a restart fails, Apply stops at once and returns an error wrapping
// ErrRestart that names the unit. The remaining units keep serving the
// previous config, so the caller can keep the old machines running. units
// must not be empty; defaulting is the caller's job (see daemon.Config).
func Apply(path string, data []byte, units []string) error {
	if len(units) == 0 {
		return errors.New("tunnel: no cloudflared units to restart")
	}
	if err := writeAtomic(path, data); err != nil {
		return err
	}
	for _, u := range units {
		if err := restartUnit(u); err != nil {
			return fmt.Errorf("%w: unit %s: %v", ErrRestart, u, err)
		}
	}
	return nil
}
