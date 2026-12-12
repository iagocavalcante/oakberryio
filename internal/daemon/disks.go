package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/iagocavalcante/oakberryio/internal/mmds"
	"github.com/iagocavalcante/oakberryio/internal/store"
	"github.com/iagocavalcante/oakberryio/internal/vm"
)

// Firecracker opens the rootfs as well as each volume for writing. Compare
// filenames and, where available, inodes (legacy paths may alias a file).
type writableDisk struct {
	path string
	info os.FileInfo
}

type diskSet []writableDisk

func writableDisks(spec vm.Spec) (diskSet, error) {
	var disks diskSet
	for _, path := range append([]string{spec.RootFS}, spec.Volumes...) {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(abs)
		if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat disk: %w", err)
		}
		disk := writableDisk{abs, info}
		if disks.overlaps(diskSet{disk}) {
			return nil, errors.New("cannot attach the same writable disk twice")
		}
		disks = append(disks, disk)
	}
	return disks, nil
}

func (disks diskSet) overlaps(other diskSet) bool {
	for _, a := range disks {
		for _, b := range other {
			if a.path == b.path || (a.info != nil && b.info != nil && os.SameFile(a.info, b.info)) {
				return true
			}
		}
	}
	return false
}

// A handle also reserves its disks while Start is in flight. Only this
// machine's lock is held over Start/Stop so unrelated apps can proceed.
type machineHandle struct {
	Handle
	disks   diskSet
	mu      sync.Mutex
	retired bool
	done    chan struct{}
	waitErr error // published by closing done
}

func (d *Deployer) startMachine(spec vm.Spec, guest mmds.Guest, disks diskSet) (*machineHandle, error) {
	h := &machineHandle{disks: disks, done: make(chan struct{})}
	h.mu.Lock()
	defer h.mu.Unlock()

	d.mu.Lock()
	if d.shuttingDown.Load() {
		d.mu.Unlock()
		return nil, errors.New("daemon is shutting down")
	}
	for id, live := range d.handles {
		if id == spec.ID || live.disks.overlaps(disks) {
			d.mu.Unlock()
			return nil, errors.New("machine or writable disk already in use")
		}
	}
	if d.handles == nil {
		d.handles = make(map[string]*machineHandle)
	}
	d.handles[spec.ID] = h
	d.mu.Unlock()

	// Firecracker runs under exec.CommandContext. It must outlive the caller.
	ctx := context.WithoutCancel(d.baseCtx())
	handle, err := d.Runtime.Start(ctx, spec, guest)
	if err != nil {
		h.retired = true
		d.removeHandle(spec.ID)
		return nil, err
	}
	h.Handle = handle
	// Start observing the process before health checks and ingress reload.
	// Promotion can reject a dead candidate without racing a second Wait.
	go func() {
		h.waitErr = handle.Wait(ctx)
		close(h.done)
	}()
	return h, nil
}

func (h *machineHandle) exited() bool {
	select {
	case <-h.done:
		return true
	default:
		return false
	}
}

func (h *machineHandle) Wait(ctx context.Context) error {
	select {
	case <-h.done:
		return h.waitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A successful Stop owns the exit, even if the watcher wakes up much later
// and rollback has already reused both the machine ID and the host PID.
func (h *machineHandle) Stop(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.retired {
		return errors.New("machine already exited")
	}
	if err := h.Handle.Stop(ctx); err != nil {
		return err
	}
	h.retired = true
	return nil
}

func (h *machineHandle) unexpectedExit() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.retired {
		return false
	}
	h.retired = true
	return true
}

// stopDiskOwner only hands off disks from this app's running machine.
// Keep its row and IP until promotion so a crash or a failed health check
// can restart the last good release with the same network identity.
func (d *Deployer) stopDiskOwner(ctx context.Context, app string, disks diskSet, emit func(string)) (*store.Machine, error) {
	machines, err := d.Store.MachinesForApp(app)
	if err != nil {
		return nil, err
	}
	var previous *store.Machine
	var owner *machineHandle
	for _, m := range machines {
		if m.State != "running" {
			continue
		}
		h := d.getHandle(m.ID)
		if h == nil {
			if m.PID == 0 {
				// A previously displaced machine is known to be stopped.
				continue
			}
			return nil, fmt.Errorf("cannot verify disks of running machine %s", m.ID)
		}
		if h.disks.overlaps(disks) {
			if previous != nil {
				return nil, errors.New("writable disks are in use by multiple machines")
			}
			previous, owner = &m, h
		}
	}
	if previous == nil {
		return nil, nil
	}
	emit("stopping previous machine before reusing writable disks...\n")
	if err := owner.Stop(ctx); err != nil {
		return nil, fmt.Errorf("stop disk owner %s: %w", previous.ID, err)
	}
	d.removeHandle(previous.ID)
	return previous, d.Store.SetMachineState(previous.ID, "running", 0)
}

func (d *Deployer) abortBoot(ctx context.Context, id string, previous *store.Machine, keepIP bool) error {
	var err error
	if keepIP {
		// A connector may still route to the candidate. Even a delayed
		// watchMachine after a failed Stop must leave this row alone.
		err = d.Store.SetMachineState(id, "failed", 0)
	}
	if h := d.getHandle(id); h != nil {
		// Stop can report the original crash when Wait has already
		// confirmed the candidate's exit. Only recover a displaced writer
		// after one of those two independent confirmations.
		if stopErr := h.Stop(ctx); stopErr != nil && !h.exited() {
			go d.watchMachine(id, h)
			return errors.Join(err, fmt.Errorf("stop candidate %s, recovery suspended: %w", id, stopErr))
		}
		d.removeHandle(id)
	}
	if keepIP {
		err = errors.Join(err, d.retireMachine(id))
	} else {
		err = d.Store.DeleteMachine(id)
	}
	if previous != nil && !d.shuttingDown.Load() {
		if restoreErr := d.reconcileOne(ctx, *previous); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restore machine %s: %w", previous.ID, restoreErr),
				d.Store.SetMachineState(previous.ID, "failed", 0))
		}
	}
	return err
}

// Never forget a running process or unlink any of its disks if the runtime
// could not confirm shutdown.
func (d *Deployer) stopTracked(ctx context.Context, m store.Machine) error {
	if h := d.getHandle(m.ID); h != nil {
		if err := h.Stop(ctx); err != nil {
			return fmt.Errorf("stop machine %s: %w", m.ID, err)
		}
		d.removeHandle(m.ID)
	} else if m.State == "running" && m.PID != 0 {
		return fmt.Errorf("cannot confirm stop for running machine %s", m.ID)
	}
	return nil
}
