// Package tunnel renders and applies the cloudflared ingress config that
// routes each app's hostname to its running machine.
package tunnel

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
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

// FullConnections is the number of edge connections a healthy connector
// holds: cloudflared's default --ha-connections.
const FullConnections = 4

// Connector is one cloudflared replica oakd restarts during a reload.
type Connector struct {
	Unit     string `toml:"unit"`      // systemd unit, e.g. "oak-cloudflared@1"
	ReadyURL string `toml:"ready_url"` // cloudflared /ready endpoint; "" = trust systemd alone
}

// Variables so tests can shorten the wait.
var (
	readyTimeout      = 30 * time.Second
	readyPollInterval = 250 * time.Millisecond
)

var readyClient = &http.Client{Timeout: 2 * time.Second}

// readyConnections queries a cloudflared /ready endpoint. It returns the
// connection count only for an HTTP 200 with valid JSON.
func readyConnections(url string) (int, error) {
	resp, err := readyClient.Get(url)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var body struct {
		ReadyConnections int `json:"readyConnections"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return 0, fmt.Errorf("status %d: bad body: %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK {
		return body.ReadyConnections, fmt.Errorf("status %d", resp.StatusCode)
	}
	return body.ReadyConnections, nil
}

// waitReady polls url until it reports FullConnections or readyTimeout
// passes. Errors while polling just mean "not ready yet"; the last
// observation is returned in the timeout error.
func waitReady(url string) error {
	deadline := time.Now().Add(readyTimeout)
	var n int
	var lastErr error
	for {
		n, lastErr = readyConnections(url)
		if lastErr == nil && n >= FullConnections {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("not ready after %s: readyConnections=%d (want %d), last error: %v",
				readyTimeout, n, FullConnections, lastErr)
		}
		time.Sleep(readyPollInterval)
	}
}

// Apply atomically writes data to path and restarts each of connectors, in
// order and one at a time, so they pick up the new config.
//
// The connectors are replicas: several cloudflared processes on the same
// tunnel. Restarting them one by one keeps at least one serving, so a deploy
// doesn't drop the apps' ingress (a single cloudflared restart cuts every
// connection for ~1s). systemd's notify READY fires when cloudflared
// registers its FIRST edge connection, not all of them, so a returning
// `systemctl restart` is too early a signal: stopping the next replica
// before this one holds all its connections leaves some edge locations with
// no live connection (observed as a 502). Hence, for connectors with a
// ReadyURL, Apply also waits until /ready reports FullConnections.
//
// If a restart fails or a connector doesn't become ready in time, Apply
// stops at once and returns an error wrapping ErrRestart that names the
// unit. Later connectors keep serving the previous config, so the caller can
// keep the old machines running. connectors must not be empty; defaulting is
// the caller's job (see daemon.Config).
func Apply(path string, data []byte, connectors []Connector) error {
	if len(connectors) == 0 {
		return errors.New("tunnel: no cloudflared connectors to restart")
	}
	if err := writeAtomic(path, data); err != nil {
		return err
	}
	for _, c := range connectors {
		if err := restartUnit(c.Unit); err != nil {
			return fmt.Errorf("%w: unit %s: %v", ErrRestart, c.Unit, err)
		}
		if c.ReadyURL == "" {
			continue
		}
		if err := waitReady(c.ReadyURL); err != nil {
			return fmt.Errorf("%w: unit %s: %v", ErrRestart, c.Unit, err)
		}
	}
	return nil
}
