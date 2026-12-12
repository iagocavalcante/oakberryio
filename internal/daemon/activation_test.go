package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iagocavalcante/oakberryio/internal/appconfig"
	"github.com/iagocavalcante/oakberryio/internal/mmds"
	"github.com/iagocavalcante/oakberryio/internal/rootfs"
	"github.com/iagocavalcante/oakberryio/internal/store"
	"github.com/iagocavalcante/oakberryio/internal/tunnel"
	"github.com/iagocavalcante/oakberryio/internal/vm"
)

func serviceConfig(app string, port int) *appconfig.Config {
	cfg := baseConfig(app)
	cfg.Services = []appconfig.Service{{InternalPort: port}}
	return cfg
}

type failedBuild struct{ *fakeRuntime }

func (*failedBuild) BuildRootfs(context.Context, string, string) (*rootfs.ImageMeta, error) {
	return nil, errors.New("injected build failure")
}

func TestRejectedDeploymentKeepsRoutesAndActiveRelease(t *testing.T) {
	for _, stage := range []string{"build", "migration", "boot", "health", "commit"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			rt := &fakeRuntime{}
			d := testDeployer(t, rt, &fakeChecker{healthy: true})
			d.Domain, d.TunnelID, d.TunnelConfig = "example.test", "tid", filepath.Join(d.DataDir, "ingress.yml")
			d.HealthTimeout, d.HealthInterval = time.Millisecond, time.Millisecond
			id, err := d.Deploy(ctx, serviceConfig("alpha", 8080), "alpha:1", nil)
			if err != nil {
				t.Fatal(err)
			}
			original, err := d.Store.Machine(id)
			if err != nil {
				t.Fatal(err)
			}
			candidate := serviceConfig("alpha", 9090)
			candidate.Domains = []string{"candidate.example.test"}
			switch stage {
			case "build":
				d.Runtime = &failedBuild{rt}
			case "migration":
				candidate.Deploy.ReleaseCommand = "migrate"
				rt.onStart = func(spec vm.Spec, guest mmds.Guest) chan error {
					if !isReleaseCommandGuest(guest) {
						t.Fatal("booted rejected release")
					}
					writeChildExitMarker(t, spec.LogPath, 1)
					return resolvedChan(nil)
				}
			case "boot":
				rt.startErr = errors.New("injected boot failure")
			case "health":
				d.Checker = &fakeChecker{}
			case "commit":
				// Lose the candidate after applying its routes but before the
				// SQLite transaction can mark it running.
				d.ApplyTunnel = func(path string, data []byte) error {
					if strings.Contains(string(data), ":9090") {
						if r, _, err := d.activeDeployment("alpha"); err != nil || r.ID != original.ReleaseID {
							t.Fatalf("premature promotion: %+v, %v", r, err)
						}
						if err := d.Store.DeleteMachine(rt.starts[1].ID); err != nil {
							t.Fatal(err)
						}
					}
					return writeTunnelOnly(path, data)
				}
			}
			if _, err := d.Deploy(ctx, candidate, "alpha:2", nil); err == nil {
				t.Fatal("accepted rejected candidate")
			}
			d.Runtime, d.Checker, d.ApplyTunnel = rt, &fakeChecker{healthy: true}, writeTunnelOnly
			rt.startErr, rt.onStart = nil, nil
			if _, err := d.Deploy(ctx, serviceConfig("beta", 3000), "beta:1", nil); err != nil {
				t.Fatal(err)
			}
			routes := readTunnel(t, d.TunnelConfig)
			if !strings.Contains(routes, fmt.Sprintf("http://%s:8080", original.IP)) || strings.Contains(routes, ":9090") || strings.Contains(routes, "candidate.example.test") {
				t.Fatalf("another app exposed rejected configuration: %s", routes)
			}
			if _, err := d.Restart(ctx, "alpha", nil); err != nil {
				t.Fatal(err)
			}
			if _, err := d.Scale(ctx, "alpha", 512, 2, nil); err != nil {
				t.Fatal(err)
			}
			if r, cfg, err := d.activeDeployment("alpha"); err != nil || r.ID != original.ReleaseID || cfg.VM.MemoryMB != 512 || cfg.Services[0].InternalPort != 8080 {
				t.Fatalf("reused rejected release/config: %+v, %+v, %v", r, cfg, err)
			}
		})
	}
}

func TestFailedFirstDeployOnlyReservesNameAndOwner(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{})
	d.HealthTimeout, d.HealthInterval = time.Millisecond, time.Millisecond
	cfg := serviceConfig("alpha", 9090)
	cfg.Domains = []string{"unapproved.example.test"}
	if _, err := d.deploy(t.Context(), cfg, "alpha:1", "alice", nil); err == nil {
		t.Fatal("accepted unhealthy app")
	}
	if owner, err := d.Store.AppOwner("alpha"); err != nil || owner != "alice" {
		t.Fatalf("reservation lost: %q, %v", owner, err)
	}
	if raw, err := d.Store.AppConfig("alpha"); err != nil || raw != "{}" {
		t.Fatalf("reserved rejected config: %q, %v", raw, err)
	}
	api := &API{Deployer: d, Store: d.Store}
	_, noConfig := api.resolveConfig("alpha", "")
	_, restart := d.Restart(t.Context(), "alpha", nil)
	_, scale := d.Scale(t.Context(), "alpha", 512, 0, nil)
	for _, err := range []error{noConfig, restart, scale} {
		if !errors.Is(err, store.ErrNoActiveRelease) {
			t.Fatalf("expected redeploy required, got %v", err)
		}
	}
}

func TestRejectedScaleRestoresOriginalAfterTunnelFailure(t *testing.T) {
	rt := &fakeRuntime{}
	d := testDeployer(t, rt, &fakeChecker{healthy: true})
	d.Domain, d.TunnelID, d.TunnelConfig = "example.test", "tid", filepath.Join(d.DataDir, "config.yml")
	id, err := d.Deploy(t.Context(), serviceConfig("alpha", 8080), "alpha:1", nil)
	if err != nil {
		t.Fatal(err)
	}
	before := readTunnel(t, d.TunnelConfig)
	d.ApplyTunnel = func(path string, data []byte) error {
		if string(data) != before {
			return tunnel.ErrRestart
		}
		return writeTunnelOnly(path, data)
	}
	if _, err := d.Scale(t.Context(), "alpha", 512, 2, nil); !errors.Is(err, tunnel.ErrRestart) || errors.Is(err, errTunnelUncertain) {
		t.Fatalf("unexpected result: %v", err)
	}
	if len(rt.starts) != 3 || rt.starts[2].ID != id || rt.starts[2].MemoryMB != 256 || rt.starts[2].CPUs != 1 || rt.starts[2].IP != rt.starts[0].IP {
		t.Fatalf("bad rollback: %+v", rt.starts)
	}
	if cfg, err := d.appConfig("alpha"); err != nil || cfg.VM.MemoryMB != 256 || cfg.VM.CPUs != 1 {
		t.Fatalf("persisted failed resize: %+v, %v", cfg, err)
	}
}

func TestFailedTunnelRestoreDoesNotRecycleCandidateIP(t *testing.T) {
	rt := &fakeRuntime{}
	d := testDeployer(t, rt, &fakeChecker{healthy: true})
	d.Domain, d.TunnelID, d.TunnelConfig = "example.test", "tid", filepath.Join(d.DataDir, "config.yml")
	if _, err := d.Deploy(t.Context(), serviceConfig("alpha", 8080), "alpha:1", nil); err != nil {
		t.Fatal(err)
	}
	d.ApplyTunnel = func(string, []byte) error { return tunnel.ErrRestart }
	if _, err := d.Deploy(t.Context(), serviceConfig("alpha", 9090), "alpha:2", nil); !errors.Is(err, errTunnelUncertain) {
		t.Fatalf("expected failure restoring routes: %v", err)
	}
	m, err := d.Store.Machine(rt.starts[1].ID)
	if err != nil || m.State != "stopped" || d.getHandle(m.ID) != nil {
		t.Fatalf("uncertain IP was not held: %+v, %v", m, err)
	}
	if ip, err := d.Store.AllocIP(); err != nil || ip == m.IP {
		t.Fatalf("reused uncertain IP %s, %v", ip, err)
	}
}

func TestStreamFailureKeepsErrorAsFinalLine(t *testing.T) {
	got := streamFailure(errors.New("health check failed\nlog tail\nok spoof"))
	if !strings.HasSuffix(got, "\nerror: health check failed\n") {
		t.Fatalf("missing terminal error in %q", got)
	}
}

func TestExitDuringReloadRejectsCandidateAndRestoresRoute(t *testing.T) {
	rt := &fakeRuntime{}
	d := testDeployer(t, rt, &fakeChecker{healthy: true})
	d.Domain, d.TunnelID, d.TunnelConfig = "example.test", "tid", filepath.Join(d.DataDir, "config.yml")
	oldID, err := d.Deploy(t.Context(), serviceConfig("alpha", 8080), "alpha:1", nil)
	if err != nil {
		t.Fatal(err)
	}
	before := readTunnel(t, d.TunnelConfig)
	rt.waitCh = make(chan error)
	d.ApplyTunnel = func(path string, data []byte) error {
		if strings.Contains(string(data), ":9090") {
			close(rt.waitCh)
			<-d.getHandle(rt.starts[1].ID).done
		}
		return writeTunnelOnly(path, data)
	}
	var progress strings.Builder
	if _, err := d.Deploy(t.Context(), serviceConfig("alpha", 9090), "alpha:2", func(line string) { progress.WriteString(line) }); err == nil || !strings.Contains(err.Error(), "candidate exited") {
		t.Fatalf("accepted dead candidate: %v", err)
	}
	if strings.Contains(progress.String(), "ok ") || d.getHandle(oldID) == nil || readTunnel(t, d.TunnelConfig) != before {
		t.Fatalf("failed to preserve old deployment: %q", progress.String())
	}
}

func TestCrashBeforeCommitHoldsCandidateIPUntilIngressRecovery(t *testing.T) {
	ctx := t.Context()
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	id, err := d.Deploy(ctx, serviceConfig("alpha", 8080), "alpha:1", nil)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := d.Store.InsertRelease("alpha", "alpha:2", "rejected", "{}", "[]", "/")
	if err != nil {
		t.Fatal(err)
	}
	ip, err := d.Store.AllocAndInsertMachine("pending", "alpha", rel, "pending-tap", 0)
	if err != nil {
		t.Fatal(err)
	}
	if errs := d.StopAll(ctx); len(errs) != 0 {
		t.Fatal(errs)
	}
	rt := &fakeRuntime{}
	cold := &Deployer{Store: d.Store, Runtime: rt, EnsureBridge: fakeEnsureBridge, DataDir: d.DataDir, LogDir: d.LogDir,
		Domain: "example.test", TunnelID: "tid", TunnelConfig: filepath.Join(d.DataDir, "config.yml"),
		ApplyTunnel: func(string, []byte) error { return tunnel.ErrRestart }}
	dm := &Daemon{Store: d.Store, Deployer: cold}
	if err := dm.Reconcile(ctx); !errors.Is(err, tunnel.ErrRestart) {
		t.Fatal(err)
	}
	if len(rt.starts) != 1 || rt.starts[0].ID != id {
		t.Fatalf("recovery booted wrong machines: %+v", rt.starts)
	}
	if allocated, err := d.Store.AllocIP(); err != nil || allocated == ip {
		t.Fatalf("recycled %q before reload, %v", ip, err)
	}
	cold.ApplyTunnel = writeTunnelOnly
	if err := cold.applyTunnel(ctx); err != nil {
		t.Fatal(err)
	}
	if allocated, err := d.Store.AllocIP(); err != nil || allocated != ip {
		t.Fatalf("leaked %q after reload, %v", ip, err)
	}
	if routes := readTunnel(t, cold.TunnelConfig); strings.Contains(routes, ip+":") || !strings.Contains(routes, ":8080") {
		t.Fatalf("bad recovered routes: %s", routes)
	}
}

func TestDestroyDefersDeletionUntilRoutesAreWithdrawn(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	d.Domain, d.TunnelID, d.TunnelConfig = "example.test", "tid", filepath.Join(d.DataDir, "config.yml")
	id, err := d.Deploy(t.Context(), serviceConfig("alpha", 8080), "alpha:1", nil)
	if err != nil {
		t.Fatal(err)
	}
	d.ApplyTunnel = func(string, []byte) error { return tunnel.ErrRestart }
	if err := d.Destroy(t.Context(), "alpha"); !errors.Is(err, tunnel.ErrRestart) {
		t.Fatalf("expected removal error, got %v", err)
	}
	if m, err := d.Store.Machine(id); err != nil || m.State != "stopped" {
		t.Fatalf("released IP before ingress withdrawal: %+v, %v", m, err)
	}
	if _, _, err := d.Store.ActiveDeployment("alpha"); err != nil {
		t.Fatalf("lost app on incomplete teardown: %v", err)
	}
	d.ApplyTunnel = writeTunnelOnly
	if err := d.Destroy(t.Context(), "alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Store.AppOwner("alpha"); !errors.Is(err, store.ErrAppNotFound) {
		t.Fatalf("app survived successful destroy: %v", err)
	}
}

func TestConcurrentAppCannotPublishAnotherAppsRejectedPort(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	d.Domain, d.TunnelID, d.TunnelConfig = "example.test", "tid", filepath.Join(d.DataDir, "config.yml")
	if _, err := d.Deploy(ctx, serviceConfig("alpha", 8080), "alpha:1", nil); err != nil {
		t.Fatal(err)
	}

	reloading, betaReady := make(chan struct{}), make(chan struct{})
	d.ApplyTunnel = func(path string, data []byte) error {
		if strings.Contains(string(data), ":9090") {
			close(reloading)
			// A second app must be able to reach the end of boot while the
			// first reload is in flight. Only the two cutovers serialize.
			select {
			case <-betaReady:
				return tunnel.ErrRestart
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return writeTunnelOnly(path, data)
	}
	alpha := make(chan error, 1)
	go func() {
		_, err := d.Deploy(ctx, serviceConfig("alpha", 9090), "alpha:2", nil)
		alpha <- err
	}()
	select {
	case <-reloading:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var output strings.Builder
	id, err := d.Deploy(ctx, serviceConfig("beta", 3000), "beta:1", func(line string) {
		output.WriteString(line)
		if strings.HasPrefix(line, "pending ") {
			close(betaReady)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-alpha; !errors.Is(err, tunnel.ErrRestart) {
		t.Fatalf("expected rejected deployment: %v", err)
	}
	if !strings.HasSuffix(output.String(), "pending "+id+"\nok "+id+"\n") {
		t.Fatalf("bad progress stream %q", output.String())
	}
	routes := readTunnel(t, d.TunnelConfig)
	if !strings.Contains(routes, ":8080") || !strings.Contains(routes, ":3000") || strings.Contains(routes, ":9090") {
		t.Fatalf("inconsistent ingress after concurrent deploys: %s", routes)
	}
}
