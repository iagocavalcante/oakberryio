package store

import (
	"errors"
	"slices"
	"testing"
)

func TestVisibleReadsRecheckOwnerAfterNameReuse(t *testing.T) {
	s := openTemp(t)
	old := Scope{Login: "alice"}
	if err := s.ReserveApp("app", old.Login); err != nil {
		t.Fatal(err)
	}
	if exists, allowed, err := s.AppAccess("app", old); err != nil || !exists || !allowed {
		t.Fatalf("original access = %t/%t, %v", exists, allowed, err)
	}

	// The original request passed the HTTP guard. Before it reads anything,
	// another request destroys the app and a new owner reuses its name.
	if err := s.DeleteApp("app"); err != nil {
		t.Fatal(err)
	}
	const config = `{"Domains":["bob.example.com"]}`
	if err := s.UpsertAppWithOwner("app", config, "bob"); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSecret("app", "BOB_TOKEN", []byte("encrypted")); err != nil {
		t.Fatal(err)
	}
	if err := s.AddAppDomain("app", "bob.example.org"); err != nil {
		t.Fatal(err)
	}
	release, err := s.InsertRelease("app", "img", "/rootfs", "[]", "[]", "/")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AllocAndInsertMachine("bob-m1", "app", release, "oak-test", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMachineState("bob-m1", "running", 123); err != nil {
		t.Fatal(err)
	}

	for _, scope := range []Scope{old, {}} {
		for _, name := range []string{"", "app"} {
			if rows, err := s.VisibleMachines(scope, name); err != nil || len(rows) != 0 {
				t.Errorf("machines for %+v = %v, %v", scope, rows, err)
			}
		}
		if rows, err := s.VisibleApps(scope, true); err != nil || len(rows) != 0 {
			t.Errorf("apps for %+v = %v, %v", scope, rows, err)
		}
		if keys, err := s.VisibleSecretKeys(scope, "app"); err != nil || len(keys) != 0 {
			t.Errorf("keys for %+v = %v, %v", scope, keys, err)
		}
		if raw, hosts, err := s.VisibleDomains(scope, "app"); !errors.Is(err, ErrAppNotFound) || raw != "" || len(hosts) != 0 {
			t.Errorf("domains for %+v = %q %v, %v", scope, raw, hosts, err)
		}
	}

	bob := Scope{Login: "bob"}
	if rows, err := s.VisibleMachines(bob, "app"); err != nil || len(rows) != 1 || rows[0].ID != "bob-m1" {
		t.Errorf("machines for new owner = %v, %v", rows, err)
	}
	if rows, err := s.VisibleApps(bob, true); err != nil || len(rows) != 1 || rows[0].DomainCount != 2 {
		t.Errorf("apps for new owner = %v, %v", rows, err)
	}
	if keys, err := s.VisibleSecretKeys(bob, "app"); err != nil || !slices.Equal(keys, []string{"BOB_TOKEN"}) {
		t.Errorf("keys for new owner = %v, %v", keys, err)
	}
	if raw, hosts, err := s.VisibleDomains(bob, "app"); err != nil || raw != config || !slices.Equal(hosts, []string{"bob.example.org"}) {
		t.Errorf("domains for new owner = %q %v, %v", raw, hosts, err)
	}
}
