//go:build linux

package vm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vishvananda/netlink"

	"github.com/iagocavalcante/oakberryio/internal/mmds"
)

// startMachine looks "firecracker" up on PATH, so these tests put this
// very binary there: a real child process with real exit statuses, and no KVM.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "firecracker" {
		fmt.Fprintln(os.Stderr, fakeVMM(os.Getenv("OAK_TEST_GUEST")))
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// fakeVMM accepts every API call; guest decides how it takes being stopped.
func fakeVMM(guest string) error {
	if guest == "hung" {
		signal.Ignore(syscall.SIGTERM)
	}
	var socket string
	for i, arg := range os.Args[1:] {
		if arg == "--api-sock" {
			socket = os.Args[i+2]
		}
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	return http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // the SDK reads the machine config back
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"vcpu_count":1,"mem_size_mib":128}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
		if guest == "obedient" && strings.Contains(string(body), "SendCtrlAltDel") {
			time.AfterFunc(10*time.Millisecond, func() { os.Exit(0) })
		}
	}))
}

// fakeSpec describes a machine that startMachine boots on fakeVMM.
func fakeSpec(t *testing.T, guest string) Spec {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(self, filepath.Join(dir, "firecracker")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("OAK_TEST_GUEST", guest)
	t.Setenv("GORACE", "atexit_sleep_ms=0") // or a -race child takes 1s to exit

	spec := testSpec()
	spec.Kernel, spec.RootFS, spec.Volumes = filepath.Join(dir, "vmlinux"), filepath.Join(dir, "root.ext4"), nil
	spec.LogPath, spec.SocketDir = filepath.Join(dir, "m1.log"), dir
	for _, path := range []string{spec.Kernel, spec.RootFS} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return spec
}

// The deployer boots the next machine on the same disks when Stop returns
// nil, and drops the deploy when it doesn't. So nil must mean "the process
// is gone", no more and no less.
func TestStop(t *testing.T) {
	for _, tt := range []struct {
		guest          string
		grace, timeout time.Duration
		stop           error  // what Stop returns
		exit           string // how the VMM ended
	}{
		{"obedient", time.Minute, time.Minute, nil, "<nil>"},
		// Ignores Ctrl-Alt-Del, so it is cut off.
		{"deaf", 100 * time.Millisecond, time.Minute, nil, "signal: terminated"},
		// Survives that too, and still owns its disks.
		{"hung", 100 * time.Millisecond, time.Second, context.DeadlineExceeded, "signal: killed"},
	} {
		t.Run(tt.guest, func(t *testing.T) {
			m, err := startMachine(t.Context(), fakeSpec(t, tt.guest), mmds.Guest{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			m.grace = tt.grace
			ctx, cancel := context.WithTimeout(t.Context(), tt.timeout)
			defer cancel()
			if err := m.Stop(ctx); !errors.Is(err, tt.stop) {
				t.Errorf("Stop = %v, want %v", err, tt.stop)
			}
			running := syscall.Kill(m.PID(), 0) == nil
			if running != (tt.stop != nil) {
				t.Errorf("after Stop, VMM running = %v", running)
			}
			if running {
				_ = syscall.Kill(m.PID(), syscall.SIGKILL)
			}
			if exit := fmt.Sprint(m.Wait(t.Context())); !strings.Contains(exit, tt.exit) {
				t.Errorf("VMM ended with %s, want %s", exit, tt.exit)
			}
		})
	}
}

// A VMM can crash before anyone asks it to stop, and a daemon shutting down
// can ask after its deadline has passed. Gone is gone either way.
func TestStopAfterExit(t *testing.T) {
	m, err := startMachine(t.Context(), fakeSpec(t, "deaf"), mmds.Guest{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(m.PID(), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if exit := fmt.Sprint(m.Wait(t.Context())); !strings.Contains(exit, "signal: killed") {
		t.Errorf("VMM ended with %s, want signal: killed", exit)
	}
	expired, cancel := context.WithCancel(t.Context())
	cancel()
	for range 30 { // select picks at random when both of its channels are ready
		if err := m.Stop(expired); err != nil {
			t.Fatalf("Stop = %v for a VMM that is gone", err)
		}
	}
}

// A tap that outlives its machine keeps the machine from ever booting again
// under the same ID, which is how Reconcile brings every app back. Creating
// network devices takes root, so CI runs this one on its own, with sudo.
func TestTapGoesWithTheMachine(t *testing.T) {
	bridge := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: "oak-test-br"}}
	if err := netlink.LinkAdd(bridge); errors.Is(err, syscall.EPERM) {
		t.Skip("creating network devices takes root")
	} else if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = netlink.LinkDel(bridge) }()
	spec := fakeSpec(t, "deaf")
	spec.Tap, spec.Bridge = "oak-test", bridge.Name

	if _, err := createTap(spec.Tap, spec.Bridge); err != nil { // left by a daemon that was killed
		t.Fatal(err)
	}
	m, err := Start(t.Context(), spec, mmds.Guest{})
	if err != nil {
		t.Fatalf("start over a leftover tap: %v", err)
	}
	if err := syscall.Kill(m.PID(), syscall.SIGKILL); err != nil { // dies without anyone calling Stop
		t.Fatal(err)
	}
	_ = m.Wait(t.Context())
	if _, err := netlink.LinkByName(spec.Tap); err == nil {
		t.Error("the tap outlived its machine")
	}
}
