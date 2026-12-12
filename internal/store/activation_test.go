package store

import (
	"database/sql"
	"errors"
	"testing"
)

func TestMigrationSelectsServingReleaseOnceAndReservesLegacyOwnership(t *testing.T) {
	path := t.TempDir() + "/oakd.db"
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// The old schema has neither the owner nor the active release column.
	if _, err := db.Exec(`CREATE TABLE apps (
		name TEXT PRIMARY KEY, node_id TEXT NOT NULL DEFAULT 'local',
		config TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT (datetime('now')))` +
		";" + schemaSQL + `
		INSERT INTO apps(name, config) VALUES ('legacy','old'), ('unproven','other');
		INSERT INTO releases(id, app, image, rootfs, cmd, env) VALUES
		  (1,'legacy','older','a','{}','[]'), (2,'legacy','active','b','{}','[]'),
		  (3,'legacy','rejected','c','{}','[]'), (4,'unproven','never','d','{}','[]');
		INSERT INTO machines(id, app, release_id, ip, tap, state) VALUES
		  ('a','legacy',1,'10.200.0.2','a','running'),
		  ('b','legacy',2,'10.200.0.3','b','running'),
		  ('c','legacy',3,'10.200.0.4','c','starting'),
		  ('d','unproven',4,'10.200.0.5','d','failed');`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	for i := range 2 {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ReserveApp("legacy", "admin"); err != nil {
			t.Fatal(err)
		}
		if owner, err := s.AppOwner("legacy"); err != nil || owner != "" {
			t.Fatalf("legacy owner %q, %v", owner, err)
		}
		if r, cfg, err := s.ActiveDeployment("legacy"); err != nil || r.ID != 2 || cfg != "old" {
			t.Fatalf("active release %+v, config %q, err %v", r, cfg, err)
		}
		if _, _, err := s.ActiveDeployment("unproven"); !errors.Is(err, ErrNoActiveRelease) {
			t.Fatalf("picked an unproven release: %v", err)
		}
		if err := s.PrepareReconcile(); err != nil {
			t.Fatal(err)
		}
		if ms, err := s.RunningMachines(); err != nil || len(ms) != 1 || ms[0].ID != "b" {
			t.Fatalf("running after reconciliation: %+v, %v", ms, err)
		}
		if i == 0 {
			if m, err := s.Machine("c"); err != nil || m.State != "stopped" {
				t.Fatalf("candidate IP released before reload: %+v, %v", m, err)
			}
		}
		if err := s.ReleaseStoppedMachines(); err != nil {
			t.Fatal(err)
		}
		if ms, err := s.MachinesForApp("legacy"); err != nil || len(ms) != 1 {
			t.Fatalf("obsolete machines still reserve IPs: %+v, %v", ms, err)
		}
		if i == 0 {
			// Reopening a migrated DB must never infer a different activation,
			// even if some other process has marked a machine as running.
			if err := s.InsertMachine("d", "unproven", 4, "10.200.0.5", "d"); err != nil {
				t.Fatal(err)
			}
			if err := s.SetMachineState("d", "running", 42); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPromoteRollsBackMismatchedMachineOrRelease(t *testing.T) {
	s := openTemp(t)
	for _, app := range []string{"one", "two"} {
		if err := s.ReserveApp(app, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(app, id string) int64 {
		t.Helper()
		rel, err := s.InsertRelease(app, id, id, "{}", "[]", "/")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AllocAndInsertMachine(id, app, rel, "tap-"+id, 1); err != nil {
			t.Fatal(err)
		}
		return rel
	}
	first := insert("one", "approved")
	if err := s.Promote("one", first, "v1", "approved", 123); err != nil {
		t.Fatal(err)
	}
	next := insert("one", "candidate")
	other := insert("two", "foreign")
	for _, tc := range []struct {
		release int64
		machine string
	}{
		{other, "foreign"}, {next, "foreign"}, {next, "approved"}, {first, "approved"}, {next, "gone"},
	} {
		if err := s.Promote("one", tc.release, "bad", tc.machine, 456); err == nil {
			t.Fatalf("accepted invalid promotion %+v", tc)
		}
		if r, cfg, err := s.ActiveDeployment("one"); err != nil || r.ID != first || cfg != "v1" {
			t.Fatalf("partial activation: %+v, %q, %v", r, cfg, err)
		}
	}
	if err := s.Promote("one", next, "v2", "candidate", 456); err != nil {
		t.Fatal(err)
	}
	if ip, err := s.ActiveMachineIP("one"); err != nil || ip.String() != "10.200.1.3" {
		t.Fatalf("older machine leaked into DNS after cutover: %v, %v", ip, err)
	}
	if err := s.PrepareReconcile(); err != nil {
		t.Fatal(err)
	}
	if ms, err := s.ActiveMachines(); err != nil || len(ms) != 1 || ms[0].ID != "candidate" || ms[0].PID != 456 {
		t.Fatalf("after cutover: %+v, %v", ms, err)
	}
}
