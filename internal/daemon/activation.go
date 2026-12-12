package daemon

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/iagocavalcante/oakberryio/internal/appconfig"
	"github.com/iagocavalcante/oakberryio/internal/store"
)

// The candidate IP must stay reserved if a connector might still route to it.
var errTunnelUncertain = errors.New("could not restore previous tunnel routes")

func (d *Deployer) activeDeployment(app string) (store.Release, *appconfig.Config, error) {
	rel, raw, err := d.Store.ActiveDeployment(app)
	if err != nil {
		return store.Release{}, nil, err
	}
	cfg, err := decodeAppConfig(app, raw)
	if err != nil {
		return store.Release{}, nil, err
	}
	if cfg.App != app {
		return store.Release{}, nil, fmt.Errorf("stored config does not match app %q", app)
	}
	return rel, cfg, nil
}

// promote serializes just the cutover with other route writers. The previous
// deployment stays authoritative in SQLite while cloudflared is reloading.
// After a crash Reconcile uses that same durable decision to restore ingress.
func (d *Deployer) promote(cfg *appconfig.Config, rel store.Release, id string, handle *machineHandle) error {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config for %s: %w", cfg.App, err)
	}
	d.tunnelMu.Lock()
	defer d.tunnelMu.Unlock()

	m, err := d.Store.Machine(id)
	if err != nil {
		return err
	}
	if m.State != "starting" || m.App != cfg.App || rel.App != m.App || m.ReleaseID != rel.ID {
		return fmt.Errorf("invalid candidate for %s release %d", cfg.App, rel.ID)
	}
	if handle.exited() || d.shuttingDown.Load() {
		return errors.New("candidate exited or daemon is shutting down before cutover")
	}
	if err = d.applyTunnelLocked(&m, cfg); err != nil {
		err = fmt.Errorf("apply tunnel config: %w", err)
	} else if handle.exited() || d.shuttingDown.Load() {
		err = errors.New("candidate exited or daemon is shutting down during cutover")
	} else {
		err = d.Store.Promote(cfg.App, rel.ID, string(raw), id, handle.PID())
	}
	if err != nil {
		// Some replicas can have picked up the new ingress even if a later
		// one failed. Reapply the committed state before releasing the IP.
		if restoreErr := d.applyTunnelLocked(nil, nil); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("%w: %w", errTunnelUncertain, restoreErr))
		}
	}
	return err
}
