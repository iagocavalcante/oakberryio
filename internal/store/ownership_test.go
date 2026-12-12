package store

import "testing"

func TestUpsertAppWithOwnerPreservesExistingOwner(t *testing.T) {
	for _, tc := range []struct{ name, owner string }{{"legacy", ""}, {"owned", "alice"}} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTemp(t)
			if err := s.UpsertAppWithOwner("app", `{"version":1}`, tc.owner); err != nil {
				t.Fatal(err)
			}
			const updated = `{"version":2}`
			if err := s.UpsertAppWithOwner("app", updated, "admin"); err != nil {
				t.Fatal(err)
			}
			if owner, err := s.AppOwner("app"); err != nil || owner != tc.owner {
				t.Fatalf("owner = %q, err = %v, want %q", owner, err, tc.owner)
			}
			if config, err := s.AppConfig("app"); err != nil || config != updated {
				t.Fatalf("config = %q, err = %v, want %q", config, err, updated)
			}
		})
	}
}
