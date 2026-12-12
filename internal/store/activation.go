package store

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
)

// migrateActiveRelease runs the backfill exactly once, in the same transaction
// as the schema change. The legacy router picked the newest running machine.
// A release row alone is not evidence that the release ever passed health.
func migrateActiveRelease(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM pragma_table_info('apps') WHERE name = 'active_release_id'
	)`).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err := tx.Exec(`ALTER TABLE apps ADD COLUMN active_release_id INTEGER
			REFERENCES releases(id) ON DELETE SET NULL`); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE apps SET active_release_id = (
			SELECT m.release_id FROM machines m JOIN releases r ON r.id = m.release_id AND r.app = m.app
			WHERE m.app = apps.name AND m.state = 'running'
			ORDER BY m.created_at DESC, m.rowid DESC LIMIT 1
		)`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ReserveApp claims a new name before preparing the first VM. Even an empty
// owner is meaningful on an existing app. Never publish a candidate config here.
func (s *Store) ReserveApp(name, owner string) error {
	_, err := s.db.Exec(`INSERT INTO apps(name, owner, config) VALUES (?, ?, '{}')
		ON CONFLICT(name) DO NOTHING`, name, owner)
	if err != nil {
		return fmt.Errorf("reserve app %s: %w", name, err)
	}
	return nil
}

var ErrNoActiveRelease = errors.New("no active release, deploy with a config first")

// ActiveDeployment reads the approved release and its effective config in one
// snapshot. Scaling changes the config but reuses the release's disk.
func (s *Store) ActiveDeployment(app string) (Release, string, error) {
	var r Release
	var config string
	err := s.db.QueryRow(`SELECT r.id, r.app, r.image, r.rootfs, r.node_id, r.cmd, r.env, r.workdir, r.created_at, a.config
		FROM apps a JOIN releases r ON r.id = a.active_release_id AND r.app = a.name
		WHERE a.name = ?`, app).Scan(&r.ID, &r.App, &r.Image, &r.RootFS, &r.NodeID, &r.Cmd, &r.Env, &r.Workdir, &r.CreatedAt, &config)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNoActiveRelease
	}
	if err != nil {
		return Release{}, "", fmt.Errorf("active deployment of %s: %w", app, err)
	}
	return r, config, nil
}

// Promote publishes the config, release and machine together. No build,
// network calls or VM operations are allowed inside this transaction.
func (s *Store) Promote(app string, releaseID int64, config, machineID string, pid int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE apps SET config = ?, active_release_id = ?
		WHERE name = ? AND EXISTS (SELECT 1 FROM releases WHERE id = ? AND app = apps.name)`,
		config, releaseID, app, releaseID)
	if err != nil {
		return fmt.Errorf("activate release: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("cannot activate release %d for %s", releaseID, app)
	}
	res, err = tx.Exec(`UPDATE machines SET state = 'running', pid = ?
		WHERE id = ? AND app = ? AND release_id = ? AND state = 'starting'`,
		pid, machineID, app, releaseID)
	if err != nil {
		return fmt.Errorf("activate machine: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("machine %s is not a candidate for %s release %d", machineID, app, releaseID)
	}
	// A stopped exclusive writer stays recoverable with its IP reserved
	// until this point. Overlapping healthy VMs still have a PID.
	if _, err := tx.Exec(`DELETE FROM machines WHERE app = ? AND id <> ?
		AND state = 'running' AND pid IS NULL`, app, machineID); err != nil {
		return fmt.Errorf("retire displaced machine: %w", err)
	}
	return tx.Commit()
}

// Pick one machine even if the daemon exited between promotion and cleanup,
// including a restart or resize that reused the same release.
const activeMachineIDs = `SELECT id FROM (
	SELECT m.id, ROW_NUMBER() OVER (PARTITION BY m.app ORDER BY m.created_at DESC, m.rowid DESC) AS position
	FROM machines m JOIN apps a ON a.name = m.app AND a.active_release_id = m.release_id
	JOIN releases r ON r.id = m.release_id AND r.app = m.app
	WHERE m.state = 'running'
) WHERE position = 1`

func (s *Store) ActiveMachines() ([]Machine, error) {
	rows, err := s.db.Query(`SELECT id, app, release_id, node_id, ip, tap, state, COALESCE(pid, 0), created_at
		FROM machines WHERE id IN (` + activeMachineIDs + `) ORDER BY created_at DESC, rowid DESC`)
	if err != nil {
		return nil, fmt.Errorf("active machines: %w", err)
	}
	return scanMachines(rows)
}

// ActiveMachineIP is the single-app lookup used by internal DNS. A
// displaced VM keeps its address for rollback but cannot serve requests.
func (s *Store) ActiveMachineIP(app string) (net.IP, error) {
	var ip string
	err := s.db.QueryRow(`SELECT m.ip FROM machines m
		JOIN apps a ON a.name = m.app AND a.active_release_id = m.release_id
		JOIN releases r ON r.id = m.release_id AND r.app = m.app
		WHERE m.app = ? AND m.state = 'running' AND m.pid > 0
		ORDER BY m.created_at DESC, m.rowid DESC LIMIT 1`, app).Scan(&ip)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("active machine IP for %s: %w", app, err)
	}
	return net.ParseIP(ip), nil
}

// PrepareReconcile is startup-only, after the previous daemon's VMs are
// gone. A crash may leave a connector routing to an uncommitted candidate.
// Keep these IPs until ingress has been successfully rebuilt.
func (s *Store) PrepareReconcile() error {
	_, err := s.db.Exec(`UPDATE machines SET state = 'stopped', pid = NULL
		WHERE id NOT IN (` + activeMachineIDs + `)`)
	if err != nil {
		return fmt.Errorf("retire interrupted machine changes: %w", err)
	}
	return nil
}

// ReleaseStoppedMachines is called under the tunnel lock after a confirmed
// reload. No long-running VM or network work happens in a SQL transaction.
func (s *Store) ReleaseStoppedMachines() error {
	if _, err := s.db.Exec(`DELETE FROM machines WHERE state = 'stopped'`); err != nil {
		return fmt.Errorf("release stopped machine IPs: %w", err)
	}
	return nil
}
