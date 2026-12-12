package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iagocavalcante/oakberryio/internal/appconfig"
	"github.com/iagocavalcante/oakberryio/internal/mmds"
	"github.com/iagocavalcante/oakberryio/internal/vm"
)

func diskConfig(t *testing.T, d *Deployer, app, path string) *appconfig.Config {
	t.Helper()
	cfg := baseConfig(app)
	if err := d.Store.UpsertApp(app, "{}"); err != nil {
		t.Fatal(err)
	}
	if err := d.Store.CreateVolume(app, "data", path, 1); err != nil {
		t.Fatal(err)
	}
	cfg.Mounts = []appconfig.Mount{{Volume: "data", Destination: "/data"}}
	return cfg
}

func TestWritableDiskCutoverOrder(t *testing.T) {
	for _, tc := range []struct {
		operation    string
		startsAtStop int
	}{
		{"restart", 1}, {"scale", 1}, {"shared-volume", 1}, {"different-images", 2},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			ctx := t.Context()
			rt := &fakeRuntime{}
			d := testDeployer(t, rt, &fakeChecker{healthy: true})
			cfg := baseConfig("hello")
			if tc.operation == "shared-volume" {
				cfg = diskConfig(t, d, cfg.App, filepath.Join(d.DataDir, "data.img"))
			}
			var stops []int
			rt.onStop = func() { stops = append(stops, len(rt.starts)) }
			first, err := d.Deploy(ctx, cfg, "img:1", nil)
			if err != nil {
				t.Fatal(err)
			}

			var second string
			switch tc.operation {
			case "restart":
				second, err = d.Restart(ctx, cfg.App, nil)
			case "scale":
				second, err = d.Scale(ctx, cfg.App, 512, 2, nil)
			default:
				second, err = d.Deploy(ctx, cfg, "img:2", nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(rt.starts) != 2 || len(stops) != 1 || stops[0] != tc.startsAtStop {
				t.Fatalf("started %d machines, stops after starts %v, want [%d]", len(rt.starts), stops, tc.startsAtStop)
			}
			rows, err := d.Store.MachinesForApp(cfg.App)
			if err != nil || len(rows) != 1 || rows[0].ID != second || d.getHandle(first) != nil || d.getHandle(second) == nil {
				t.Fatalf("cutover left stale machine: %+v, %v", rows, err)
			}
		})
	}
}

// Faults apply to exactly one generation so a failed boot can be recovered.
type diskRuntime struct {
	*fakeRuntime
	startAttempt, failStartAt, failStopAt int
}

var errDiskRuntime = errors.New("injected runtime error")

func (r *diskRuntime) Start(ctx context.Context, spec vm.Spec, guest mmds.Guest) (Handle, error) {
	r.startAttempt++
	if r.startAttempt == r.failStartAt {
		return nil, errDiskRuntime
	}
	h, err := r.fakeRuntime.Start(ctx, spec, guest)
	if r.startAttempt == r.failStopAt {
		return &failedStopHandle{h}, err
	}
	return h, err
}

type failedStopHandle struct{ Handle }

func (*failedStopHandle) Stop(context.Context) error { return errDiskRuntime }

func TestWritableDiskStopFailureBlocksReplacementAndDestroy(t *testing.T) {
	rt := &diskRuntime{fakeRuntime: &fakeRuntime{}, failStopAt: 1}
	d := testDeployer(t, rt, &fakeChecker{healthy: true})
	path := filepath.Join(d.DataDir, "data.img")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := diskConfig(t, d, "hello", path)
	id, err := d.Deploy(t.Context(), cfg, "img:1", nil)
	if err != nil {
		t.Fatal(err)
	}
	first := d.getHandle(id)
	if _, err := d.Deploy(t.Context(), cfg, "img:2", nil); !errors.Is(err, errDiskRuntime) {
		t.Fatalf("unconfirmed stop: %v", err)
	}
	if err := d.Destroy(t.Context(), cfg.App); !errors.Is(err, errDiskRuntime) {
		t.Fatalf("destroy after unconfirmed stop: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	rows, err := d.Store.MachinesForApp(cfg.App)
	if err != nil || len(rows) != 1 || rows[0].ID != id || rows[0].State != "running" || d.getHandle(id) != first || rt.startAttempt != 1 {
		t.Fatalf("lost active writer on failed stop: %+v, starts %d, %v", rows, rt.startAttempt, err)
	}
}

func TestWritableDiskFailureRestoresPreviousMachine(t *testing.T) {
	for _, failure := range []string{"start", "health"} {
		t.Run(failure, func(t *testing.T) {
			wait := make(chan error)
			rt := &diskRuntime{fakeRuntime: &fakeRuntime{waitCh: wait, nextPID: 40}}
			d := testDeployer(t, rt, &fakeChecker{healthy: true})
			d.HealthTimeout, d.HealthInterval = time.Millisecond, time.Millisecond
			cfg := diskConfig(t, d, "hello", filepath.Join(d.DataDir, "data.img"))
			cfg.Services = []appconfig.Service{{InternalPort: 8080}}
			id, err := d.Deploy(t.Context(), cfg, "img:1", nil)
			if err != nil {
				t.Fatal(err)
			}
			original := d.getHandle(id)
			rt.waitCh = nil
			// Reuse the original PID to exercise late exits independently of PID checks.
			if failure == "start" {
				rt.failStartAt, rt.nextPID = 2, 40
			} else {
				d.Checker = &fakeChecker{}
				rt.nextPID = 39
			}
			candidate := *cfg
			candidate.VM.MemoryMB = 512
			if _, err := d.Deploy(t.Context(), &candidate, "img:2", nil); err == nil {
				t.Fatal("candidate unexpectedly succeeded")
			}
			close(wait)
			// Invoke the same delayed callback synchronously as well.
			d.watchMachine(id, original)
			restored := d.getHandle(id)
			if restored == nil || restored == original || restored.PID() != original.PID() || rt.startAttempt != 3 {
				t.Fatalf("expected replacement handle for %s after recovery, starts %d", id, rt.startAttempt)
			}
			before, after := rt.starts[0], rt.starts[len(rt.starts)-1]
			if after.ID != id || before.RootFS != after.RootFS || before.Volumes[0] != after.Volumes[0] || before.IP != after.IP || before.MemoryMB != after.MemoryMB {
				t.Fatalf("restored wrong VM: before %+v, after %+v", before, after)
			}
			rows, err := d.Store.MachinesForApp(cfg.App)
			if err != nil || len(rows) != 1 || rows[0].ID != id || rows[0].State != "running" || int(rows[0].PID) != restored.PID() {
				t.Fatalf("bad recovery state: %+v, %v", rows, err)
			}
		})
	}
}

func TestWritableDiskUnconfirmedCandidateStopPreventsRollback(t *testing.T) {
	rt := &diskRuntime{fakeRuntime: &fakeRuntime{}, failStopAt: 2}
	d := testDeployer(t, rt, &fakeChecker{healthy: true})
	d.HealthTimeout, d.HealthInterval = time.Millisecond, time.Millisecond
	cfg := baseConfig("hello")
	cfg.Services = []appconfig.Service{{InternalPort: 8080}}
	if _, err := d.Deploy(t.Context(), cfg, "img:1", nil); err != nil {
		t.Fatal(err)
	}
	d.Checker = &fakeChecker{}
	if _, err := d.Restart(t.Context(), cfg.App, nil); !errors.Is(err, errDiskRuntime) {
		t.Fatalf("want failed candidate stop, got %v", err)
	}
	if _, err := d.Restart(t.Context(), cfg.App, nil); err == nil {
		t.Fatal("allowed another writer after an unconfirmed stop")
	}
	rows, err := d.Store.MachinesForApp(cfg.App)
	if err != nil || len(rows) != 2 || rt.startAttempt != 2 || d.getHandle(rt.starts[1].ID) == nil {
		t.Fatalf("lost candidate IP or started another writer: %+v, attempts %d, %v", rows, rt.startAttempt, err)
	}
}

func TestWritableDiskClaimsCoverInFlightStartsAndAliases(t *testing.T) {
	entered, unblock := make(chan struct{}), make(chan struct{})
	rt := &fakeRuntime{onStart: func(spec vm.Spec, _ mmds.Guest) chan error {
		if spec.ID == "one" {
			close(entered)
			<-unblock
		}
		return nil
	}}
	d := testDeployer(t, rt, &fakeChecker{healthy: true})
	path, alias := filepath.Join(d.DataDir, "disk.img"), filepath.Join(d.DataDir, "link.img")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, alias); err != nil {
		t.Fatal(err)
	}
	start := func(spec vm.Spec) error {
		disks, err := writableDisks(spec)
		if err != nil {
			return err
		}
		_, err = d.startMachine(spec, mmds.Guest{}, disks)
		return err
	}
	done := make(chan error, 1)
	go func() { done <- start(vm.Spec{ID: "one", RootFS: path}) }()
	<-entered
	err := start(vm.Spec{ID: "two", RootFS: "other-root", Volumes: []string{alias}})
	otherErr := start(vm.Spec{ID: "independent", RootFS: "different-disk"})
	close(unblock)
	if err == nil || !strings.Contains(err.Error(), "already in use") || otherErr != nil {
		t.Fatalf("overlap = %v, independent = %v", err, otherErr)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := writableDisks(vm.Spec{RootFS: path, Volumes: []string{alias}}); err == nil {
		t.Fatal("accepted duplicate drive on one machine")
	}
}

func TestReconcileAvoidsDuplicateWriters(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	for _, app := range []string{"alpha", "beta"} {
		cfg := diskConfig(t, d, app, filepath.Join(d.DataDir, app))
		if _, err := d.Deploy(t.Context(), cfg, "img:1", nil); err != nil {
			t.Fatal(err)
		}
	}
	if errs := d.StopAll(t.Context()); len(errs) != 0 {
		t.Fatal(errs)
	}
	// On disk after restart two legacy paths now resolve to the same volume.
	a, b := filepath.Join(d.DataDir, "alpha"), filepath.Join(d.DataDir, "beta")
	if err := os.WriteFile(a, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(a, b); err != nil {
		t.Fatal(err)
	}
	rt := &fakeRuntime{}
	cold := &Deployer{Store: d.Store, Runtime: rt, DataDir: d.DataDir, LogDir: d.LogDir, EnsureBridge: fakeEnsureBridge}
	dm := &Daemon{Store: d.Store, Deployer: cold}
	if err := dm.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows, err := d.Store.RunningMachines()
	if err != nil || len(rows) != 1 || len(rt.starts) != 1 || rows[0].ID != rt.starts[0].ID {
		t.Fatalf("running %+v, starts %+v, err %v", rows, rt.starts, err)
	}
}
