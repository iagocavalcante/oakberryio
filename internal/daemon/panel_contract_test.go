package daemon

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/iagocavalcante/oakberryio/internal/mmds"
	"github.com/iagocavalcante/oakberryio/internal/vm"
)

// TestPanelContract lets the Phoenix suite drive this same fixture with the
// real oak binary. A standalone Go checkout needs neither Elixir nor a panel.
func TestPanelContract(t *testing.T) {
	script, enabled := os.LookupEnv("OAK_PANEL_CONTRACT")
	if !enabled {
		t.Skip("set OAK_PANEL_CONTRACT to the absolute path of the panel test runner")
	}
	if !filepath.IsAbs(script) {
		t.Fatal("OAK_PANEL_CONTRACT must be an absolute executable path")
	}

	// Only the daemon should use the fake Docker PATH.
	env := os.Environ()
	socket := startPanelFixture(t)
	cmd := exec.CommandContext(t.Context(), script)
	cmd.Env = append(env, "OAK_CONTRACT_SOCKET="+socket)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("panel contract: %v", err)
	}
}

func startPanelFixture(t *testing.T) string {
	t.Helper()
	return servePanelFixture(t, nil)
}

// servePanelFixture runs the real mux and SQLite store. It never touches
// Firecracker, the host network, a registry, or the operator's credentials.
// Tests using it must not run in parallel because the daemon looks up docker
// in the process PATH.
func servePanelFixture(t *testing.T, beforeStart func(string)) string {
	t.Helper()
	// Unix socket names have a short platform limit. macOS's default temp
	// path can already use most of it before the test name is appended.
	dir, err := os.MkdirTemp("/tmp", "oak-contract-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(fixtureDocker), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir) // No fallback to an installed docker executable.

	wait := make(chan error)
	rt := &fakeRuntime{waitCh: wait, onStart: func(spec vm.Spec, guest mmds.Guest) chan error {
		if beforeStart != nil {
			beforeStart(guest.App)
		}
		if err := os.WriteFile(spec.LogPath, []byte("ready "+guest.App+"\n"), 0600); err != nil {
			t.Errorf("write fixture logs: %v", err)
		}
		return nil
	}}
	d := testDeployer(t, rt, &fakeChecker{healthy: true})
	t.Cleanup(func() {
		if errs := d.StopAll(context.Background()); len(errs) > 0 {
			t.Errorf("stop fake machines: %v", errs)
		}
		close(wait)
	})
	d.Domain = "apps.test"
	d.Registry = "localhost:5000"
	d.TunnelID = "fixture"
	d.TunnelConfig = filepath.Join(d.DataDir, "tunnel.yml")
	d.Identity, err = age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	// Real active releases make restart, scale and destroy meaningful, too.
	for _, app := range []struct{ name, owner string }{{"theirs", "bob"}, {"legacy", ""}} {
		if _, err := d.deploy(t.Context(), baseConfig(app.name), "nginx:latest", app.owner, nil); err != nil {
			t.Fatalf("seed %q: %v", app.name, err)
		}
	}

	socket := filepath.Join(dir, "oakd.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	api := &API{Store: d.Store, Deployer: d, Metrics: &metricsHolder{}}
	srv := &http.Server{Handler: api.Mux()}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			srv.Close()
			t.Errorf("shutdown fixture: %v", err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve fixture: %v", err)
		}
	})
	return socket
}

// Inspect the extracted context, never interpret its Dockerfile. The markers
// exercise failures after the HTTP 200 response has already started.
const fixtureDocker = `#!/bin/sh
set -eu
case "$1" in
  build)
    for context do :; done
    test -f "$5"
    if test -e "$context/.env" || test -L "$context/.env"; then
      echo 'unexpected .env in build context'
      exit 1
    fi
    if test -e "$context/FAIL_BUILD"; then
      echo 'FAIL_BUILD'
      exit 1
    fi
    echo 'fixture build'
    ;;
  push)
    echo "fixture push $2"
    ;;
  *) exit 2 ;;
esac
`
