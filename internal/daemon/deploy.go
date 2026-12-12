// Package daemon implements oakd: the deploy orchestrator, health checker,
// HTTP API and process wiring. It depends only on cross-platform packages
// directly (internal/rootfs, internal/vm's pure Spec/MACFromIP, internal/
// mmds, internal/store, internal/tunnel, internal/secrets, internal/
// appconfig) so it builds and its tests run on darwin. The only
// platform-specific piece -- actually pulling images, formatting ext4, and
// booting Firecracker -- sits behind the Runtime interface, implemented for
// real in runtime_linux.go and stubbed in runtime_other.go.
package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"filippo.io/age"

	"github.com/iagocavalcante/oakberryio/internal/appconfig"
	"github.com/iagocavalcante/oakberryio/internal/mmds"
	"github.com/iagocavalcante/oakberryio/internal/rootfs"
	"github.com/iagocavalcante/oakberryio/internal/secrets"
	"github.com/iagocavalcante/oakberryio/internal/store"
	"github.com/iagocavalcante/oakberryio/internal/tunnel"
	"github.com/iagocavalcante/oakberryio/internal/vm"
)

// Runtime performs the platform-specific halves of a deploy: turning an
// image reference into a bootable rootfs, and booting a microVM from a
// vm.Spec. See runtime_linux.go for the real implementation.
type Runtime interface {
	BuildRootfs(ctx context.Context, image string, out string) (*rootfs.ImageMeta, error)
	Start(ctx context.Context, spec vm.Spec, meta mmds.Guest) (Handle, error)
}

// Handle is a running machine, however Runtime started it.
type Handle interface {
	PID() int
	Stop(ctx context.Context) error
	// Wait blocks until the underlying process exits, however it exits (a
	// clean shutdown from inside the guest, a crash, or Stop's own kill).
	// The Deployer uses it to notice an unexpected exit and reconcile the
	// store, see watchMachine.
	Wait(ctx context.Context) error
}

// Checker is a single health check against a machine's service.
type Checker interface {
	Healthy(ctx context.Context, ip string, port int, path string) error
}

// vsockGuestCID is the guest Context Identifier oakd assigns every
// machine's vsock device. All machines use the same CID: each one is a
// separate Firecracker process with its own vsock namespace (the host UDS
// path, not the CID, is what makes one machine's vsock device distinct from
// another's), so there is no need to allocate a unique CID per machine.
const vsockGuestCID uint32 = 3

// vsockSocketPath returns the host-side Unix-domain socket path Firecracker
// exposes for machine id's vsock device, given oakd's socket directory. Used
// both when booting a machine (vm.Spec.VsockUDS) and by the ssh bridge
// (handleSSH) to dial it.
func vsockSocketPath(socketDir, id string) string {
	return filepath.Join(socketDir, id+"_vsock.sock")
}

// subnetForApp resolves app's tenant subnet index from its recorded owner
// (apps.owner, set at create time by ReserveApp), allocating a new
// subnet the first time that owner deploys anything. Every place that boots
// a machine (bootFromRelease, runReleaseCommand, reconcileOne) calls this
// so the same owner always lands on the same bridge.
func (d *Deployer) subnetForApp(app string) (int, error) {
	owner, err := d.Store.AppOwner(app)
	if err != nil {
		return 0, fmt.Errorf("app owner for %s: %w", app, err)
	}
	idx, err := d.Store.SubnetForOwner(owner)
	if err != nil {
		return 0, fmt.Errorf("subnet for owner of %s: %w", app, err)
	}
	return idx, nil
}

// releaseCmd is the JSON encoding written to the releases.cmd column: the
// image's entrypoint and cmd kept as separate slices (rather than a single
// concatenated one) so an empty entrypoint round-trips distinctly from an
// empty cmd. Nothing else reads this column yet except Reconcile, via
// decodeReleaseCmd.
type releaseCmd struct {
	Entrypoint []string `json:"entrypoint"`
	Cmd        []string `json:"cmd"`
}

// Deployer runs the deploy flow: build rootfs, allocate resources, boot,
// health check, roll over, and re-render the tunnel config.
type Deployer struct {
	Store    *store.Store
	Runtime  Runtime
	Checker  Checker
	DataDir  string
	LogDir   string
	Identity *age.X25519Identity // nil if secrets aren't configured; buildGuestEnv skips them then

	// Registry is the local Docker registry handleBuild (internal/daemon/
	// build.go) pushes remote-build images to: image refs are
	// "<Registry>/<app>:<unixnano>", the same shape cmd/oak's local
	// runDeploy pushes to via OAK_REGISTRY. Defaults to "localhost:5000"
	// via Config.applyDefaults.
	Registry string

	// BaseCtx is the context passed to Runtime.Start (via
	// context.WithoutCancel), instead of the per-call ctx a caller like an
	// HTTP handler passes to Deploy. firecracker-go-sdk's VMCommandBuilder
	// runs the VMM under exec.CommandContext(ctx, ...): if that ctx is the
	// request's own context, it's cancelled the instant the HTTP handler
	// returns and kills the VMM immediately after boot. BaseCtx should live
	// for the daemon process's lifetime (e.g. the ctx cancelled by SIGTERM in
	// cmd/oakd/main.go) so machines outlive the request that started them.
	// Defaults to context.Background() when nil, so existing callers/tests
	// that never set it keep working.
	BaseCtx context.Context

	Kernel    string // defaults to /var/lib/oak/kernel/vmlinux, see kernel()
	SocketDir string // defaults to <DataDir>/run, see socketDir()

	// EnsureBridge idempotently ensures a tenant subnet's bridge (and its
	// DNS listener) exist before a machine boots onto it, returning the
	// bridge's name (e.g. "oak3") and gateway IP (e.g. "10.200.3.1"). Set
	// by Daemon.New to a real netlink-backed implementation (linux only);
	// tests that never boot a real machine through Deploy/Reconcile can
	// leave it nil, and tests that do (see testDeployer) set a fake.
	EnsureBridge func(idx int) (bridge, gateway string, err error)

	Domain           string
	TunnelID         string
	TunnelConfig     string             // path cloudflared reads its config from
	TunnelConnectors []tunnel.Connector // cloudflared replicas, restarted one at a time
	TunnelCreds      string             // cloudflared credentials-file path; defaults per credsFile()
	APIPort          int

	// DNS manages Cloudflare records for custom domains; nil means DNS
	// management is off (no token configured) and DNS statuses are reported
	// as "unknown" with manual instructions.
	DNS DNSClient

	// StaticRoutes are extra ingress rules applyTunnel appends verbatim
	// after the per-app machine routes and before the oakberryio.<domain> API
	// route -- see Config.StaticRoutes in daemon.go.
	StaticRoutes []tunnel.Route

	// ApplyTunnel writes the rendered cloudflared config and reloads
	// cloudflared. Nil means tunnel.Apply; tests swap it to control
	// whether the reload succeeds.
	ApplyTunnel func(path string, data []byte) error

	// HealthTimeout/HealthInterval override the health-check poll budget
	// (default 60s / 1s) -- present so tests can exercise a failing health
	// check without actually waiting a minute.
	HealthTimeout  time.Duration
	HealthInterval time.Duration

	// shuttingDown is set by StopAll when the daemon is being stopped. While
	// set, watchMachine leaves each machine's row 'running' instead of
	// deleting it on the exit StopAll triggers, so a graceful `systemctl
	// restart oakd` recovers exactly like a crash does: Reconcile restarts
	// the approved VM for each app on the next start.
	shuttingDown atomic.Bool

	mu      sync.Mutex
	handles map[string]*machineHandle

	// Serialize promotion with every tunnel refresh. Never hold mu or a
	// database transaction while waiting for a connector to restart.
	tunnelMu sync.Mutex
}

// Deploy prepares a new release without changing the approved deployment.
// A rejected candidate is stopped and its IP released once both shutdown
// and withdrawal from ingress have been confirmed.
//
// progress, if non-nil, is called with human-readable lines as the deploy
// proceeds (e.g. for streaming to an HTTP client). It is a per-call
// parameter rather than a Deployer field so that concurrent Deploy calls for
// different apps never cross-write into each other's progress stream.
func (d *Deployer) Deploy(ctx context.Context, cfg *appconfig.Config, image string, progress func(string)) (string, error) {
	return d.deploy(ctx, cfg, image, "", progress)
}

func (d *Deployer) deploy(ctx context.Context, cfg *appconfig.Config, image, owner string, progress func(string)) (string, error) {
	emit := func(msg string) {
		if progress != nil {
			progress(msg)
		}
	}

	if err := d.Store.ReserveApp(cfg.App, owner); err != nil {
		return "", err
	}

	emit("building rootfs...\n")
	// ponytail: old rootfs images under <DataDir>/images/<app>/ from previous
	// releases are never pruned; add a retention sweep (keep last N) if disk
	// usage becomes a problem.
	rootfsPath := filepath.Join(d.DataDir, "images", cfg.App, fmt.Sprintf("%d.ext4", time.Now().UnixNano()))
	if err := os.MkdirAll(filepath.Dir(rootfsPath), 0755); err != nil {
		return "", fmt.Errorf("mkdir %s: %w", filepath.Dir(rootfsPath), err)
	}
	meta, err := d.Runtime.BuildRootfs(ctx, image, rootfsPath)
	if err != nil {
		return "", fmt.Errorf("build rootfs: %w", err)
	}

	cmdJSON, err := json.Marshal(releaseCmd{Entrypoint: meta.Entrypoint, Cmd: meta.Cmd})
	if err != nil {
		return "", fmt.Errorf("marshal release cmd: %w", err)
	}
	envJSON, err := json.Marshal(meta.Env)
	if err != nil {
		return "", fmt.Errorf("marshal release env: %w", err)
	}
	releaseID, err := d.Store.InsertRelease(cfg.App, image, rootfsPath, string(cmdJSON), string(envJSON), meta.WorkingDir)
	if err != nil {
		return "", fmt.Errorf("insert release: %w", err)
	}

	rel := store.Release{
		ID:      releaseID,
		App:     cfg.App,
		Image:   image,
		RootFS:  rootfsPath,
		Cmd:     string(cmdJSON),
		Env:     string(envJSON),
		Workdir: meta.WorkingDir,
	}

	if cfg.Deploy.ReleaseCommand != "" {
		if err := d.runReleaseCommand(ctx, cfg, rel, progress); err != nil {
			return "", fmt.Errorf("release command failed, deploy aborted: %w", err)
		}
	}

	return d.bootFromRelease(ctx, cfg, rel, progress)
}

// runReleaseCommand runs cfg.Deploy.ReleaseCommand to completion in a
// transient microVM booted from rel's rootfs, gating Deploy on its exit
// status (fly.toml's release_command equivalent, e.g. database migrations).
// Only Deploy calls this -- Restart/Scale/Reconcile reboot an app's existing
// release without ever re-running it, see bootFromRelease's and
// reconcileOne's callers.
//
// The transient machine boots with the app's full env (buildGuestEnv, so
// DATABASE_URL and secrets are present) and network (so *.internal
// resolves), same as a real machine, but deliberately unlike one:
//   - no volumes and no health check -- it's not going to serve anything;
//   - its guest argv is overridden to run the release command through a
//     shell (["/bin/sh", "-lc", cmd]) instead of the image's own
//     entrypoint/cmd, so pipes/args/&& in the configured command work;
//   - its machine row reserves a real IP and its handle claims the
//     writable rootfs, but it never becomes active or receives traffic.
//     The serving VM may reuse the rootfs only after the release job exits.
//
// The Firecracker VMM's own exit doesn't carry the guest child's exit
// status, so this reads it back from the guest's serial console log via the
// "oak-init: child-exit status=<N>" marker oak-init prints right before
// powering off (see cmd/oak-init/main.go's run and lastChildExitStatus) --
// a documented, stringly-typed oakd<->oak-init contract; both live in this
// one codebase. Exit 0 is success; anything else, or the marker never
// appearing at all (e.g. the guest crashed first), fails with the release
// command and the log tail attached.
func (d *Deployer) runReleaseCommand(ctx context.Context, cfg *appconfig.Config, rel store.Release, progress func(string)) (err error) {
	emit := func(msg string) {
		if progress != nil {
			progress(msg)
		}
	}
	emit("running release command...\n")

	imageEnv, err := decodeReleaseEnv(rel.Env)
	if err != nil {
		return err
	}

	id, err := newMachineID()
	if err != nil {
		return fmt.Errorf("generate release machine id: %w", err)
	}
	tap := "oak-" + id[:8]

	idx, err := d.subnetForApp(cfg.App)
	if err != nil {
		return fmt.Errorf("release machine %s: %w", id, err)
	}
	bridge, gateway, err := d.EnsureBridge(idx)
	if err != nil {
		return fmt.Errorf("ensure bridge for release machine %s: %w", id, err)
	}

	ip, err := d.Store.AllocAndInsertMachine(id, cfg.App, rel.ID, tap, idx)
	if err != nil {
		return fmt.Errorf("alloc ip and insert release machine %s: %w", id, err)
	}
	defer func() {
		err = errors.Join(err, d.abortBoot(context.WithoutCancel(ctx), id, nil, false))
	}()

	mac, err := vm.MACFromIP(ip)
	if err != nil {
		return fmt.Errorf("mac from ip %s: %w", ip, err)
	}
	envMap, err := d.buildGuestEnv(cfg, imageEnv)
	if err != nil {
		return fmt.Errorf("build guest env: %w", err)
	}

	logDir := filepath.Join(d.LogDir, cfg.App)
	if err := os.MkdirAll(logDir, 0755); err != nil {
		return fmt.Errorf("mkdir log dir %s: %w", logDir, err)
	}
	logPath := filepath.Join(logDir, id+".log")

	guest := mmds.Guest{
		MachineID: id,
		App:       cfg.App,
		IP:        ip + "/24",
		Gateway:   gateway,
		DNS:       gateway,
		Env:       envMap,
		// Run the release command through a shell instead of the image's own
		// entrypoint/cmd, exactly like fly.toml's release_command, so
		// pipes/args/&& in the configured command work.
		Entrypoint: []string{"/bin/sh", "-lc", cfg.Deploy.ReleaseCommand},
		WorkingDir: rel.Workdir,
	}
	spec := vm.Spec{
		ID:        id,
		Kernel:    d.kernel(),
		RootFS:    rel.RootFS,
		Tap:       tap,
		Bridge:    bridge,
		MAC:       mac,
		IP:        ip + "/24",
		Gateway:   gateway,
		MemoryMB:  int64(cfg.VM.MemoryMB),
		CPUs:      int64(cfg.VM.CPUs),
		LogPath:   logPath,
		SocketDir: d.socketDir(),
		VsockUDS:  vsockSocketPath(d.socketDir(), id),
		GuestCID:  vsockGuestCID,
	}

	// Same stale-socket guard as bootFromRelease/reconcileOne.
	if err := os.Remove(filepath.Join(d.socketDir(), id+".sock")); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale socket for %s: %w", id, err)
	}
	if err := os.Remove(spec.VsockUDS); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale vsock socket for %s: %w", id, err)
	}

	disks, err := writableDisks(spec)
	if err != nil {
		return fmt.Errorf("release command disks: %w", err)
	}
	handle, err := d.startMachine(spec, guest, disks)
	if err != nil {
		return fmt.Errorf("start release machine: %w", err)
	}

	if err := handle.Wait(ctx); err != nil {
		return fmt.Errorf("release command %q: wait for machine: %w\n--- last 50 lines of %s ---\n%s",
			cfg.Deploy.ReleaseCommand, err, logPath, readLastLines(logPath, 50))
	}

	// handle.Wait returns when the VMM process exits, which can be marginally
	// before Firecracker's final flush of the guest serial console to the log
	// file -- so oak-init's "child-exit status=N" line (the last thing the
	// guest prints) may not be on disk yet the instant Wait returns. Poll the
	// log briefly for the marker rather than reading once and racing that
	// flush; a genuinely crashed guest never wrote it and we fall through to
	// the error after the short deadline.
	var status int
	var ok bool
	deadline := time.Now().Add(5 * time.Second)
	for {
		if status, ok = lastChildExitStatus(logPath); ok || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ok {
		return fmt.Errorf("release command %q: no exit status found (guest may have crashed before oak-init could report one)\n--- last 50 lines of %s ---\n%s",
			cfg.Deploy.ReleaseCommand, logPath, readLastLines(logPath, 50))
	}
	if status != 0 {
		return fmt.Errorf("release command %q exited %d\n--- last 50 lines of %s ---\n%s",
			cfg.Deploy.ReleaseCommand, status, logPath, readLastLines(logPath, 50))
	}

	emit("release command succeeded\n")
	return nil
}

// bootFromRelease is Deploy's "boot half": it builds a fresh VM spec/guest
// from cfg (VM size, env, services, volumes) and rel (rootfs, entrypoint,
// cmd, env, workdir -- decoded the same way reconcileOne decodes a stored
// release), boots it, health-gates the cutover, and on success stops the
// app's previous machines and re-renders the tunnel config. Deploy calls
// this right after inserting a brand new release; Restart and Scale call it
// with the app's active release to reboot without a rebuild.
//
// Before promotion, failure tears down the candidate and reboots any
// displaced writer. Its IP stays reserved if ingress rollback is uncertain.
func (d *Deployer) bootFromRelease(ctx context.Context, cfg *appconfig.Config, rel store.Release, progress func(string)) (machineID string, err error) {
	emit := func(msg string) {
		if progress != nil {
			progress(msg)
		}
	}

	rc, err := decodeReleaseCmd(rel.Cmd)
	if err != nil {
		return "", err
	}
	imageEnv, err := decodeReleaseEnv(rel.Env)
	if err != nil {
		return "", err
	}

	volSpecs, mounts, err := d.resolveVolumes(cfg)
	if err != nil {
		return "", fmt.Errorf("resolve volumes: %w", err)
	}

	id, err := newMachineID()
	if err != nil {
		return "", fmt.Errorf("generate machine id: %w", err)
	}
	tap := "oak-" + id[:8]

	idx, err := d.subnetForApp(cfg.App)
	if err != nil {
		return "", fmt.Errorf("machine %s: %w", id, err)
	}
	bridge, gateway, err := d.EnsureBridge(idx)
	if err != nil {
		return "", fmt.Errorf("ensure bridge for machine %s: %w", id, err)
	}

	ip, err := d.Store.AllocAndInsertMachine(id, cfg.App, rel.ID, tap, idx)
	if err != nil {
		return "", fmt.Errorf("alloc ip and insert machine %s: %w", id, err)
	}
	promoted := false
	var displaced *store.Machine
	defer func() {
		if !promoted {
			err = errors.Join(err, d.abortBoot(context.WithoutCancel(ctx), id, displaced, errors.Is(err, errTunnelUncertain)))
		}
	}()

	mac, err := vm.MACFromIP(ip)
	if err != nil {
		return "", fmt.Errorf("mac from ip %s: %w", ip, err)
	}

	envMap, err := d.buildGuestEnv(cfg, imageEnv)
	if err != nil {
		return "", fmt.Errorf("build guest env: %w", err)
	}

	logDir := filepath.Join(d.LogDir, cfg.App)
	if err := os.MkdirAll(logDir, 0755); err != nil {
		return "", fmt.Errorf("mkdir log dir %s: %w", logDir, err)
	}
	logPath := filepath.Join(logDir, id+".log")

	guest := mmds.Guest{
		MachineID:  id,
		App:        cfg.App,
		IP:         ip + "/24",
		Gateway:    gateway,
		DNS:        gateway,
		Env:        envMap,
		Entrypoint: rc.Entrypoint,
		Cmd:        rc.Cmd,
		WorkingDir: rel.Workdir,
		Mounts:     mounts,
	}
	spec := vm.Spec{
		ID:        id,
		Kernel:    d.kernel(),
		RootFS:    rel.RootFS,
		Volumes:   volSpecs,
		Tap:       tap,
		Bridge:    bridge,
		MAC:       mac,
		IP:        ip + "/24",
		Gateway:   gateway,
		MemoryMB:  int64(cfg.VM.MemoryMB),
		CPUs:      int64(cfg.VM.CPUs),
		LogPath:   logPath,
		SocketDir: d.socketDir(),
		VsockUDS:  vsockSocketPath(d.socketDir(), id),
		GuestCID:  vsockGuestCID,
	}

	// A leftover socket file at this machine ID's path (e.g. from a previous
	// crash of oakd itself, or of Firecracker, before this ID's row was
	// cleaned up) makes firecracker-go-sdk's Config.Validate fail with "file
	// already exists" before it ever tries to boot.
	if err := os.Remove(filepath.Join(d.socketDir(), id+".sock")); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("remove stale socket for %s: %w", id, err)
	}
	if err := os.Remove(spec.VsockUDS); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("remove stale vsock socket for %s: %w", id, err)
	}

	disks, err := writableDisks(spec)
	if err != nil {
		return "", fmt.Errorf("writable disks: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	displaced, err = d.stopDiskOwner(context.WithoutCancel(ctx), cfg.App, disks, emit)
	if err != nil {
		return "", err
	}

	emit("starting machine...\n")
	handle, err := d.startMachine(spec, guest, disks)
	if err != nil {
		return "", fmt.Errorf("start machine: %w", err)
	}

	if len(cfg.Services) > 0 {
		emit("waiting for health check...\n")
	}
	if err := d.awaitHealthy(ctx, cfg, ip, emit); err != nil {
		return "", fmt.Errorf("%w\n--- last 50 lines of %s ---\n%s", err, logPath, readLastLines(logPath, 50))
	}

	// A remote client can recover a dropped progress stream by checking
	// this exact ID. A pending marker never indicates success.
	emit(fmt.Sprintf("pending %s\n", id))
	if err := d.promote(cfg, rel, id, handle); err != nil {
		return "", fmt.Errorf("promote machine %s: %w", id, err)
	}
	promoted = true
	go d.watchMachine(id, handle)

	// Even a disconnected client needs the old VM retired after cutover.
	if err := d.stopOldMachines(context.WithoutCancel(ctx), cfg.App, id); err != nil {
		return id, fmt.Errorf("machine %s is active, failed to stop previous machines for %s: %w", id, cfg.App, err)
	}
	emit(fmt.Sprintf("ok %s\n", id))
	return id, nil
}

// Restart boots the last approved release, even after a rejected deploy.
func (d *Deployer) Restart(ctx context.Context, app string, progress func(string)) (string, error) {
	rel, cfg, err := d.activeDeployment(app)
	if err != nil {
		return "", fmt.Errorf("restart %s: %w", app, err)
	}
	return d.bootFromRelease(ctx, cfg, rel, progress)
}

// Scale stages the new VM size against the active release. A failed
// cutover leaves the previously approved size intact.
func (d *Deployer) Scale(ctx context.Context, app string, memoryMB, cpus int, progress func(string)) (string, error) {
	rel, cfg, err := d.activeDeployment(app)
	if err != nil {
		return "", fmt.Errorf("scale %s: %w", app, err)
	}
	if memoryMB != 0 {
		cfg.VM.MemoryMB = memoryMB
	}
	if cpus != 0 {
		cfg.VM.CPUs = cpus
	}
	return d.bootFromRelease(ctx, cfg, rel, progress)
}

// Destroy stops app's VMs and removes the app from ingress before
// deleting the release history, secrets, volumes and on-disk artifacts.
// Machines are stopped and deleted first because both releases and machines
// carry a foreign key on apps.name; deleting the app row before that would
// fail (or, if it somehow succeeded, orphan those rows).
func (d *Deployer) Destroy(ctx context.Context, app string) error {
	machines, err := d.Store.MachinesForApp(app)
	if err != nil {
		return fmt.Errorf("list machines for %s: %w", app, err)
	}
	// Keep each stopped VM's IP reserved until all connectors have removed
	// the app. A failed reload leaves a retryable destroy and intact data.
	for _, m := range machines {
		if err := d.stopTracked(ctx, m); err != nil {
			return err
		}
		if err := d.retireMachine(m.ID); err != nil {
			return err
		}
	}
	if err := d.applyTunnel(ctx); err != nil {
		return fmt.Errorf("remove routes before destroying %s: %w", app, err)
	}

	if err := d.Store.DeleteReleasesForApp(app); err != nil {
		return err
	}
	if err := d.Store.DeleteSecretsForApp(app); err != nil {
		return err
	}
	volumes, err := d.Store.Volumes(app)
	if err != nil {
		return err
	}
	if err := d.Store.DeleteVolumesForApp(app); err != nil {
		return err
	}
	// Panel-added domains go with the app (foreign key on apps.name). Their
	// DNS records are deliberately left alone: oak never deletes DNS on a
	// destroy, only on an explicit domain removal.
	if err := d.Store.DeleteDomainsForApp(app); err != nil {
		return err
	}
	if err := d.Store.DeleteApp(app); err != nil {
		return err
	}

	// Remove on-disk artifacts. Registry blobs (<registry>/<app>:*) are left
	// in place.
	// ponytail: no registry GC here; add a sweep of the registry's blob
	// store keyed by app name if disk usage from destroyed apps' images
	// becomes a problem.
	if err := os.RemoveAll(filepath.Join(d.DataDir, "images", app)); err != nil {
		return fmt.Errorf("remove images for %s: %w", app, err)
	}
	if err := os.RemoveAll(filepath.Join(d.LogDir, app)); err != nil {
		return fmt.Errorf("remove logs for %s: %w", app, err)
	}
	// Only remove recorded paths: legacy flat filenames can share prefixes.
	for _, v := range volumes {
		if err := os.Remove(v.Path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove volume file %s: %w", v.Path, err)
		}
	}

	return nil
}

// Retire under the same lock as ingress snapshots and IP release. A render
// already in progress may still contain this machine's address.
func (d *Deployer) retireMachine(id string) error {
	d.tunnelMu.Lock()
	defer d.tunnelMu.Unlock()
	return d.Store.SetMachineState(id, "stopped", 0)
}

// watchMachine blocks until handle's underlying process exits, then -- only
// if the store still shows this exact machine (by ID and PID) as "running",
// meaning nothing else has already superseded it (a later deploy's
// stopOldMachines, or Reconcile after a daemon restart) -- marks it stopped,
// drops the in-memory handle, and best-effort re-renders the tunnel config
// so the dead machine's route disappears. Runs for the lifetime of the
// daemon process, hence BaseCtx rather than any per-call ctx.
func (d *Deployer) watchMachine(id string, handle *machineHandle) {
	waitErr := handle.Wait(context.WithoutCancel(d.baseCtx()))
	if !handle.unexpectedExit() {
		return
	}
	d.removeHandle(id)

	// If the daemon is shutting down, this exit was triggered by StopAll.
	// Leave the row 'running' (and the tunnel untouched) so Reconcile brings
	// the machine back on the next start; deleting it here is what made a
	// graceful `systemctl restart oakd` lose every machine.
	if d.shuttingDown.Load() {
		return
	}

	m, err := d.Store.Machine(id)
	if err != nil {
		// Row is gone entirely: another path (stopOldMachines, a failed
		// deploy's cleanup) already deleted it. Nothing to reconcile.
		return
	}
	// A candidate whose Stop failed was never promoted. Its IP can
	// finally be released now that its exit has been observed.
	if m.State == "starting" {
		if err := d.Store.DeleteMachine(id); err != nil {
			log.Printf("oakd: delete failed candidate %s: %v", id, err)
		}
		return
	}
	if m.State != "running" || int(m.PID) != handle.PID() {
		// Superseded by a later deploy/reconcile before this exit was
		// observed; that path owns the row now.
		return
	}

	if waitErr != nil {
		log.Printf("oakd: machine %s exited with error: %v", id, waitErr)
	}
	if err := d.retireMachine(id); err != nil {
		log.Printf("oakd: mark machine %s stopped after exit: %v", id, err)
		return
	}
	if err := d.applyTunnel(context.WithoutCancel(d.baseCtx())); err != nil {
		log.Printf("oakd: re-apply tunnel after machine %s exited: %v", id, err)
	}
}

// awaitHealthy polls Checker.Healthy for up to the configured budget
// (default 60s, every 1s). An app with no services defined has nothing to
// check and is considered healthy immediately.
// awaitHealthy polls the machine's first service until it answers, the
// budget runs out, or ctx ends. It emits a heartbeat line every
// healthHeartbeat while waiting: the deploy stream is otherwise silent for
// the whole boot, and a proxy in front of oakd's TCP listener (the
// Cloudflare Tunnel, for `oak deploy` from CI) resets an idle response
// stream after about a minute, even though the deploy itself carries on.
func (d *Deployer) awaitHealthy(ctx context.Context, cfg *appconfig.Config, ip string, emit func(string)) error {
	if len(cfg.Services) == 0 {
		return nil
	}
	svc := cfg.Services[0]

	timeout := d.HealthTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	interval := d.HealthInterval
	if interval <= 0 {
		interval = time.Second
	}

	started := time.Now()
	deadline := started.Add(timeout)
	nextBeat := started.Add(healthHeartbeat)
	var lastErr error
	for {
		lastErr = d.Checker.Healthy(ctx, ip, svc.InternalPort, svc.Check.Path)
		if lastErr == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("health check never passed: %w", lastErr)
		}
		if now := time.Now(); now.After(nextBeat) {
			emit(fmt.Sprintf("still waiting for health check (%ds)...\n", int(now.Sub(started).Seconds())))
			nextBeat = now.Add(healthHeartbeat)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// healthHeartbeat is how often awaitHealthy writes a progress line while a
// machine is still booting. Well under the ~60s after which the tunnel
// gives up on a silent stream.
const healthHeartbeat = 10 * time.Second

// stopOldMachines stops and deletes every other running machine for app.
// IPs in this design are only ever held by live machine rows, so a stopped
// machine is deleted outright rather than kept around in a "stopped" state;
// the releases table already preserves history.
func (d *Deployer) stopOldMachines(ctx context.Context, app, newID string) error {
	machines, err := d.Store.MachinesForApp(app)
	if err != nil {
		return fmt.Errorf("list machines for %s: %w", app, err)
	}
	for _, m := range machines {
		if m.ID == newID || m.State != "running" {
			continue
		}
		if err := d.stopTracked(ctx, m); err != nil {
			return err
		}
		// Promotion already confirmed that all replicas switched away.
		if err := d.Store.DeleteMachine(m.ID); err != nil {
			return err
		}
	}
	return nil
}

// resolveVolumes matches cfg's [[mounts]] entries against app's created
// volumes, in mount order, assigning /dev/vdb, /dev/vdc, ... in that same
// order (the root disk is implicitly /dev/vda via vm.Spec.RootFS).
func (d *Deployer) resolveVolumes(cfg *appconfig.Config) ([]string, []mmds.Mount, error) {
	if len(cfg.Mounts) == 0 {
		return nil, nil, nil
	}
	available, err := d.Store.Volumes(cfg.App)
	if err != nil {
		return nil, nil, fmt.Errorf("list volumes for %s: %w", cfg.App, err)
	}
	byName := make(map[string]store.Volume, len(available))
	for _, v := range available {
		byName[v.Name] = v
	}

	volSpecs := make([]string, 0, len(cfg.Mounts))
	mounts := make([]mmds.Mount, 0, len(cfg.Mounts))
	for i, m := range cfg.Mounts {
		v, ok := byName[m.Volume]
		if !ok {
			return nil, nil, fmt.Errorf("mount references unknown volume %q for app %s (create it first)", m.Volume, cfg.App)
		}
		volSpecs = append(volSpecs, v.Path)
		mounts = append(mounts, mmds.Mount{
			Device: fmt.Sprintf("/dev/vd%c", 'b'+i),
			Dest:   m.Destination,
		})
	}
	return volSpecs, mounts, nil
}

// buildGuestEnv resolves the guest's final environment: image env as the
// base, app config [env] overriding it, decrypted secrets overriding that,
// and PORT defaulted to the first service's internal_port if the app
// declares services and PORT isn't already set by any of the above layers.
func (d *Deployer) buildGuestEnv(cfg *appconfig.Config, imageEnv []string) (map[string]string, error) {
	override := make(map[string]string, len(cfg.Env))
	for k, v := range cfg.Env {
		override[k] = v
	}

	if d.Identity != nil && d.Store != nil {
		encrypted, err := d.Store.Secrets(cfg.App)
		if err != nil {
			return nil, fmt.Errorf("load secrets for %s: %w", cfg.App, err)
		}
		identity := d.Identity.String()
		for k, ct := range encrypted {
			pt, err := secrets.Decrypt(identity, ct)
			if err != nil {
				return nil, fmt.Errorf("decrypt secret %s/%s: %w", cfg.App, k, err)
			}
			override[k] = string(pt)
		}
	}

	if len(cfg.Services) > 0 {
		_, inOverride := override["PORT"]
		if !inOverride && !envSliceHasKey(imageEnv, "PORT") {
			override["PORT"] = strconv.Itoa(cfg.Services[0].InternalPort)
		}
	}

	if _, ok := override["PATH"]; !ok && !envSliceHasKey(imageEnv, "PATH") {
		override["PATH"] = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}

	return envSliceToMap(mmds.MergeEnv(imageEnv, override)), nil
}

func envSliceHasKey(env []string, key string) bool {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

func envSliceToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if i := strings.IndexByte(kv, '='); i >= 0 {
			m[kv[:i]] = kv[i+1:]
		}
	}
	return m
}

// applyTunnel refreshes ingress exclusively from committed deployments.
func (d *Deployer) applyTunnel(_ context.Context) error {
	d.tunnelMu.Lock()
	defer d.tunnelMu.Unlock()
	return d.applyTunnelLocked(nil, nil)
}

// A candidate replaces exactly one app in this render. It remains in
// 'starting' until both the connector reload and the database commit succeed.
func (d *Deployer) applyTunnelLocked(candidate *store.Machine, proposed *appconfig.Config) error {
	if d.TunnelID == "" || d.TunnelConfig == "" {
		return d.Store.ReleaseStoppedMachines()
	}
	machines, err := d.Store.ActiveMachines()
	if err != nil {
		return fmt.Errorf("list active machines: %w", err)
	}
	if candidate != nil {
		machines = append([]store.Machine{*candidate}, machines...)
	}

	routes := make([]tunnel.Route, 0, len(machines)+1)
	for _, m := range machines {
		var cfg *appconfig.Config
		if candidate != nil && m.App == candidate.App {
			if m.ID != candidate.ID {
				continue
			}
			cfg = proposed
		} else {
			cfg, err = d.appConfig(m.App)
			if err != nil {
				return fmt.Errorf("app config for %s: %w", m.App, err)
			}
		}
		if len(cfg.Services) == 0 {
			continue // nothing to route to without a declared service port
		}
		service := fmt.Sprintf("http://%s:%d", m.IP, cfg.Services[0].InternalPort)
		routes = append(routes, tunnel.Route{
			Hostname: fmt.Sprintf("%s.%s", m.App, d.Domain),
			Service:  service,
		})
		for _, domain := range cfg.Domains {
			routes = append(routes, tunnel.Route{
				Hostname: domain,
				Service:  service,
			})
		}
		hosts, err := d.Store.AppDomains(m.App)
		if err != nil {
			return fmt.Errorf("panel domains for %s: %w", m.App, err)
		}
		for _, domain := range hosts {
			routes = append(routes, tunnel.Route{
				Hostname: domain,
				Service:  service,
			})
		}
	}

	routes = append(routes, d.StaticRoutes...)

	routes = append(routes, tunnel.Route{
		Hostname: fmt.Sprintf("oakberryio.%s", d.Domain),
		Service:  fmt.Sprintf("http://127.0.0.1:%d", d.APIPort),
	})

	data := tunnel.Render(d.TunnelID, d.credsFile(), routes)
	apply := d.ApplyTunnel
	if apply == nil {
		apply = func(path string, data []byte) error {
			return tunnel.Apply(path, data, d.TunnelConnectors)
		}
	}
	if err := apply(d.TunnelConfig, data); err != nil {
		return err
	}
	return d.Store.ReleaseStoppedMachines()
}

// Read committed configuration directly so a concurrent reader can never
// overwrite a newer deployment with a cached value.
func (d *Deployer) appConfig(app string) (*appconfig.Config, error) {
	raw, err := d.Store.AppConfig(app)
	if err != nil {
		return nil, fmt.Errorf("load app config %s: %w", app, err)
	}
	return decodeAppConfig(app, raw)
}

func decodeAppConfig(app, raw string) (*appconfig.Config, error) {
	var cfg appconfig.Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, fmt.Errorf("decode app config %s: %w", app, err)
	}
	return &cfg, nil
}

func (d *Deployer) getHandle(id string) *machineHandle {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.handles[id]
}

func (d *Deployer) removeHandle(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.handles, id)
}

// StopAll gracefully stops every machine this process currently holds a
// live handle for, returning any per-machine stop errors keyed by machine
// ID. Used on daemon shutdown.
func (d *Deployer) StopAll(ctx context.Context) map[string]error {
	// Mark shutdown before stopping anything so every watchMachine goroutine
	// sees it when the Stop below makes its handle.Wait return, and leaves the
	// row 'running' for Reconcile instead of deleting it.
	d.shuttingDown.Store(true)

	d.mu.Lock()
	handles := make(map[string]Handle, len(d.handles))
	for id, h := range d.handles {
		handles[id] = h
	}
	d.mu.Unlock()

	errs := make(map[string]error)
	for id, h := range handles {
		if err := h.Stop(ctx); err != nil {
			errs[id] = err
			continue
		}
		d.removeHandle(id)
	}
	return errs
}

func (d *Deployer) kernel() string {
	if d.Kernel != "" {
		return d.Kernel
	}
	return "/var/lib/oak/kernel/vmlinux"
}

func (d *Deployer) socketDir() string {
	if d.SocketDir != "" {
		return d.SocketDir
	}
	return filepath.Join(d.DataDir, "run")
}

// baseCtx returns BaseCtx, defaulting to context.Background() so Deployers
// built directly (tests, or any future caller that never sets BaseCtx) don't
// hand context.WithoutCancel a nil parent, which panics.
func (d *Deployer) baseCtx() context.Context {
	if d.BaseCtx != nil {
		return d.BaseCtx
	}
	return context.Background()
}

func (d *Deployer) credsFile() string {
	if d.TunnelCreds != "" {
		return d.TunnelCreds
	}
	return fmt.Sprintf("/root/.cloudflared/%s.json", d.TunnelID)
}

// newMachineID returns a random 12-hex-char machine ID.
func newMachineID() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// readLastLines returns the last n lines of the file at path, or a
// placeholder describing why it couldn't be read.
func readLastLines(path string, n int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("(could not read log %s: %v)", path, err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// childExitMarker is the prefix of the line oak-init prints to the guest's
// serial console right before powering off, for every run (see
// cmd/oak-init/main.go's run): "oak-init: child-exit status=<N>". It's the
// only way to recover a guest child's exit status, since the Firecracker
// VMM's own exit doesn't carry one -- a documented oakd<->oak-init contract.
const childExitMarker = "oak-init: child-exit status="

// lastChildExitStatus scans the guest console log at path for the LAST
// childExitMarker and returns the status it reports. It reads from the end of
// the log (rather than the first match) so an application that happens to
// print similar-looking text to its own stdout earlier in the log -- which
// lands in the same file -- can never be mistaken for the real marker
// oak-init prints exactly once, at the very end. The marker is matched as a
// substring anywhere in the line, not just at the line start: the guest's own
// last output can share the line with it (e.g. Elixir's Logger emits a
// trailing ANSI reset "\x1b[0m" that ends up right before oak-init's marker),
// so a prefix match would miss it. ok is false if the marker never appears
// (e.g. the guest crashed before oak-init could print it) or the log can't be
// read at all.
func lastChildExitStatus(path string) (status int, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	lines := strings.Split(string(data), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		idx := strings.LastIndex(lines[i], childExitMarker)
		if idx < 0 {
			continue
		}
		rest := lines[i][idx+len(childExitMarker):]
		// Take the leading (optionally negative) integer, ignoring any
		// trailing junk on the line (carriage returns, escape codes).
		end := 0
		for end < len(rest) && (rest[end] == '-' || (rest[end] >= '0' && rest[end] <= '9')) {
			end++
		}
		n, err := strconv.Atoi(rest[:end])
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// decodeReleaseCmd parses the JSON stored in a release's cmd column.
func decodeReleaseCmd(cmdJSON string) (releaseCmd, error) {
	var rc releaseCmd
	if err := json.Unmarshal([]byte(cmdJSON), &rc); err != nil {
		return releaseCmd{}, fmt.Errorf("decode release cmd: %w", err)
	}
	return rc, nil
}

// decodeReleaseEnv parses the JSON stored in a release's env column (the
// image's raw baked-in env, pre-merge with app config or secrets).
func decodeReleaseEnv(envJSON string) ([]string, error) {
	var env []string
	if err := json.Unmarshal([]byte(envJSON), &env); err != nil {
		return nil, fmt.Errorf("decode release env: %w", err)
	}
	return env, nil
}
