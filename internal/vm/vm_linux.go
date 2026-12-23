//go:build linux

package vm

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	firecracker "github.com/firecracker-microvm/firecracker-go-sdk"
	"github.com/vishvananda/netlink"

	"github.com/iagocavalcante/oakberryio/internal/mmds"
)

// Machine is a running Firecracker microVM. Its host-side resources (tap
// device, serial console log file) are released when the VMM exits, whether
// it was stopped or died on its own.
type Machine struct {
	fc   *firecracker.Machine
	done chan struct{} // closed once the VMM is gone and its resources are released
	err  error         // how the VMM exited; published by closing done
	// pid is cached at boot time. firecracker-go-sdk's own Machine.PID
	// returns an error once its exit channel is closed (i.e. after the
	// process has exited), which would make PID() below start returning 0
	// right when callers most need it -- e.g. the daemon's watchMachine
	// goroutine compares PID() against the store's row *after* Wait
	// returns, precisely when the SDK's own PID() has gone stale.
	pid   int
	grace time.Duration // how long Stop gives the guest to power itself off
}

// Start creates spec.Tap on spec.Bridge, boots a Firecracker microVM per
// spec, and pushes meta into its MMDS before the guest starts running. On
// any error after the tap is created, the tap is deleted.
func Start(ctx context.Context, spec Spec, meta mmds.Guest) (*Machine, error) {
	tap, err := createTap(spec.Tap, spec.Bridge)
	if err != nil {
		return nil, fmt.Errorf("vm: create tap %s: %w", spec.Tap, err)
	}

	m, err := startMachine(ctx, spec, meta, tap)
	if err != nil {
		_ = netlink.LinkDel(tap)
		return nil, err
	}
	return m, nil
}

// createTap creates a tap device named name and attaches it to bridge. An
// empty bridge falls back to "oak0" (the admin/legacy tenant subnet's
// bridge, also the only one that ever existed before per-tenant subnets) --
// a safety net for any caller that forgets to set Spec.Bridge, not the
// primary way callers pick a bridge; every real caller in this codebase
// sets it explicitly from the machine's resolved tenant subnet.
func createTap(name, bridge string) (netlink.Link, error) {
	if bridge == "" {
		bridge = "oak0"
	}

	attrs := netlink.NewLinkAttrs()
	attrs.Name = name
	tap := &netlink.Tuntap{LinkAttrs: attrs, Mode: netlink.TUNTAP_MODE_TAP}
	// A daemon that died before releasing this tap left it behind. Nothing
	// is using it: the name comes from the machine ID, and systemd takes the
	// daemon's VMMs down along with it. Look for the tap up front: LinkAdd's
	// failure on an existing one is EBUSY (it asks for exclusive use),
	// flattened into plain text by netlink.
	if stale, err := netlink.LinkByName(name); err == nil {
		if err := netlink.LinkDel(stale); err != nil {
			return nil, fmt.Errorf("delete leftover: %w", err)
		}
	}
	if err := netlink.LinkAdd(tap); err != nil {
		return nil, fmt.Errorf("link add: %w", err)
	}

	br, err := netlink.LinkByName(bridge)
	if err != nil {
		_ = netlink.LinkDel(tap)
		return nil, fmt.Errorf("bridge %s: %w", bridge, err)
	}
	if err := netlink.LinkSetMaster(tap, br); err != nil {
		_ = netlink.LinkDel(tap)
		return nil, fmt.Errorf("set master %s: %w", bridge, err)
	}
	if err := netlink.LinkSetUp(tap); err != nil {
		_ = netlink.LinkDel(tap)
		return nil, fmt.Errorf("set up: %w", err)
	}
	return tap, nil
}

func startMachine(ctx context.Context, spec Spec, meta mmds.Guest, tap netlink.Link) (*Machine, error) {
	cfg, err := BuildConfig(spec)
	if err != nil {
		return nil, fmt.Errorf("vm: build config: %w", err)
	}

	logFile, err := os.OpenFile(spec.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, fmt.Errorf("open serial console log %s: %w", spec.LogPath, err)
	}

	// Firecracker writes the guest's serial console (ttyS0, per the
	// "console=ttyS0" kernel arg in BuildConfig) to the VMM process's own
	// stdout/stderr. That's a different thing from firecracker.Config.
	// LogPath/LogLevel, which configures Firecracker's own operational
	// logging and isn't used here. So capturing what the guest prints means
	// giving the VMM process itself a redirected stdout/stderr, via a
	// custom command in place of the SDK's default (which points at our own
	// os.Stdout/os.Stderr).
	cmd := firecracker.VMCommandBuilder{}.
		WithBin("firecracker").
		WithSocketPath(cfg.SocketPath).
		WithStdout(logFile).
		WithStderr(logFile).
		Build(ctx)

	fcMachine, err := firecracker.NewMachine(ctx, cfg, firecracker.WithProcessRunner(cmd))
	if err != nil {
		logFile.Close()
		return nil, fmt.Errorf("new machine: %w", err)
	}

	// Machine.SetMetadata (PutMmds) talks to the Firecracker API socket,
	// which only exists once the VMM process is running. Machine.Start
	// first runs the FcInit handler chain (which starts the VMM, then wires
	// up drives/network/MMDS config) and only afterwards calls
	// startInstance, the action that actually boots the guest's vCPUs. The
	// SDK's default FcInit chain (v1.0.0) does not include a metadata
	// handler, so we append one: it runs at the end of that chain, meaning
	// after the socket exists but still strictly before the guest ever
	// executes, guaranteeing oak-init's first MMDS request already sees it.
	fcMachine.Handlers.FcInit = fcMachine.Handlers.FcInit.Append(firecracker.NewSetMetadataHandler(meta))

	if err := fcMachine.Start(ctx); err != nil {
		// Start can fail after the VMM has opened the drives (for example
		// while sending MMDS). The SDK owns cmd.Wait. Wait on the SDK's
		// exit channel before the deployer can reuse those drives. If no
		// child was spawned, the channel may never be closed.
		if cmd.Process != nil {
			if killErr := cmd.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
				err = errors.Join(err, fmt.Errorf("stop partial boot: %w", killErr))
			}
			_ = fcMachine.Wait(context.WithoutCancel(ctx))
		}
		logFile.Close()
		return nil, fmt.Errorf("start machine: %w", err)
	}

	// Cache the PID now, while the process is definitely still running --
	// see the pid field's doc comment for why this can't just be read from
	// the SDK on demand.
	pid, _ := fcMachine.PID()

	m := &Machine{fc: fcMachine, done: make(chan struct{}), pid: pid, grace: 10 * time.Second}
	go func() {
		m.err = fcMachine.Wait(context.Background())
		if tap != nil {
			if err := netlink.LinkDel(tap); err != nil {
				log.Printf("oakd: delete tap %s: %v", tap.Attrs().Name, err)
			}
		}
		_ = logFile.Close()
		close(m.done)
	}()
	return m, nil
}

// PID returns the Firecracker VMM process's host PID, or 0 if unavailable.
// It is cached from boot time (see the pid field), not re-queried from the
// SDK, precisely because it must still report the right value after the
// process has exited.
func (m *Machine) PID() int {
	return m.pid
}

// Stop asks the guest to shut down cleanly (Ctrl-Alt-Del, which the kernel
// arg reboot=k turns into a reboot that oak-init intercepts as a poweroff),
// then force-kills the VMM if it hasn't exited within m.grace. It returns
// nil once the VMM is gone, however it went, and only then: the deployer
// takes nil as leave to boot the next machine on the same disks. Its exit
// status is not a failure to stop, since a VMM cut off by StopVMM always
// ends with "signal: terminated".
func (m *Machine) Stop(ctx context.Context) error {
	_ = m.fc.Shutdown(ctx)

	graceCtx, cancel := context.WithTimeout(ctx, m.grace)
	defer cancel()
	if m.exited(graceCtx) {
		return nil
	}
	if err := m.fc.StopVMM(); err != nil {
		return fmt.Errorf("force stop: %w", err)
	}
	if !m.exited(ctx) {
		return fmt.Errorf("force stop: %w", ctx.Err())
	}
	return nil
}

// exited waits for the VMM to go until ctx ends. A VMM that is already gone
// counts as gone even then: select alone would pick either answer.
func (m *Machine) exited(ctx context.Context) bool {
	select {
	case <-m.done:
	case <-ctx.Done():
	}
	select {
	case <-m.done:
		return true
	default:
		return false
	}
}

// Wait blocks until the VMM process exits and its resources are released.
func (m *Machine) Wait(ctx context.Context) error {
	select {
	case <-m.done:
		return m.err
	case <-ctx.Done():
		return ctx.Err()
	}
}
