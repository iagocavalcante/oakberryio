package store

import (
	"database/sql"
	"fmt"
)

// Scope comes from oakd's authenticated operator or the trusted panel.
// The zero value cannot see any apps, including legacy apps without owners.
type Scope struct {
	Login string
	Admin bool
}

// Bind Admin, Login in that order. Every read uses the same snapshot for
// ownership and data. Checking only once in HTTP middleware could mix two
// different owners if an app is destroyed and its name reused mid-request.
const visibleOwner = `(? OR (a.owner <> '' AND a.owner = ?))`

// AppAccess additionally protects names with operator-provisioned resources
// from before a first deploy. Secrets and volumes have no foreign key to apps.
// An ordinary user may only create an app if its name is truly unused.
func (s *Store) AppAccess(name string, scope Scope) (exists, allowed bool, err error) {
	var owner sql.NullString
	var reserved bool
	err = s.db.QueryRow(`SELECT (SELECT owner FROM apps WHERE name = ?1),
		EXISTS (SELECT 1 FROM secrets WHERE app = ?1) OR
		EXISTS (SELECT 1 FROM volumes WHERE app = ?1)`, name).Scan(&owner, &reserved)
	if err != nil {
		return false, false, fmt.Errorf("check app access: %w", err)
	}
	if !owner.Valid {
		return false, scope.Admin || (scope.Login != "" && !reserved), nil
	}
	return true, scope.Admin || (scope.Login != "" && owner.String == scope.Login), nil
}

// AppListing contains only metadata suitable for an API response.
type AppListing struct {
	AppInfo
	DomainCount int
}

// VisibleApps counts custom domains in the listing query itself, so a
// subsequent lookup by name cannot reveal the next owner's domain count.
func (s *Store) VisibleApps(scope Scope, detail bool) ([]AppListing, error) {
	rows, err := s.db.Query(`SELECT a.name, a.owner,
		CASE WHEN ? AND json_valid(a.config) THEN
			COALESCE(json_array_length(a.config, '$.Domains'), json_array_length(a.config, '$.domains'), 0)
			+ (SELECT count(*) FROM app_domains d WHERE d.app = a.name)
		ELSE 0 END
		FROM apps a WHERE `+visibleOwner+` ORDER BY a.name`, detail, scope.Admin, scope.Login)
	if err != nil {
		return nil, fmt.Errorf("list visible apps: %w", err)
	}
	defer rows.Close()
	var apps []AppListing
	for rows.Next() {
		var app AppListing
		if err := rows.Scan(&app.Name, &app.Owner, &app.DomainCount); err != nil {
			return nil, fmt.Errorf("scan visible app: %w", err)
		}
		apps = append(apps, app)
	}
	return apps, rows.Err()
}

// VisibleMachines returns an app's entire machine list or, for the metrics
// endpoint (empty name), the running machines across all permitted apps.
func (s *Store) VisibleMachines(scope Scope, app string) ([]Machine, error) {
	rows, err := s.db.Query(`SELECT m.id, m.app, m.release_id, m.node_id, m.ip, m.tap,
		m.state, COALESCE(m.pid, 0), m.created_at
		FROM machines m JOIN apps a ON a.name = m.app WHERE `+visibleOwner+`
		AND CASE WHEN ? = '' THEN m.state = 'running' ELSE m.app = ? END
		ORDER BY m.created_at DESC, m.rowid DESC`, scope.Admin, scope.Login, app, app)
	if err != nil {
		return nil, fmt.Errorf("list visible machines: %w", err)
	}
	return scanMachines(rows)
}

// VisibleSecretKeys never reads the encrypted values into the API process.
// An operator can also list secrets prepared before the app's first deploy.
func (s *Store) VisibleSecretKeys(scope Scope, app string) ([]string, error) {
	rows, err := s.db.Query(`SELECT s.key FROM secrets s LEFT JOIN apps a ON a.name = s.app
		WHERE s.app = ? AND `+visibleOwner+` ORDER BY s.key`, app, scope.Admin, scope.Login)
	if err != nil {
		return nil, fmt.Errorf("list visible secrets: %w", err)
	}
	defer rows.Close()
	keys := []string{}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("scan visible key: %w", err)
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// VisibleDomains returns one snapshot of the config and the panel domains.
// Never hold a database connection across a DNS call.
func (s *Store) VisibleDomains(scope Scope, app string) (string, []string, error) {
	rows, err := s.db.Query(`SELECT a.config, d.hostname FROM apps a
		LEFT JOIN app_domains d ON d.app = a.name
		WHERE a.name = ? AND `+visibleOwner+` ORDER BY d.hostname`, app, scope.Admin, scope.Login)
	if err != nil {
		return "", nil, fmt.Errorf("list visible domains: %w", err)
	}
	defer rows.Close()
	var config string
	var hosts []string
	found := false
	for rows.Next() {
		var host sql.NullString
		if err := rows.Scan(&config, &host); err != nil {
			return "", nil, fmt.Errorf("scan visible domain: %w", err)
		}
		found = true
		if host.Valid {
			hosts = append(hosts, host.String)
		}
	}
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	if !found {
		return "", nil, ErrAppNotFound
	}
	return config, hosts, nil
}
