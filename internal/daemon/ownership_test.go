package daemon

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAdminRedeployPreservesOwnerAndSubnet(t *testing.T) {
	for _, tc := range []struct {
		name, owner string
		healthy     bool
	}{
		{"legacy/success", "", true},
		{"legacy/failure", "", false},
		{"owned/success", "alice", true},
		{"owned/failure", "alice", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waitCh := make(chan error)
			d := testDeployer(t, &fakeRuntime{waitCh: waitCh}, &fakeChecker{healthy: true})
			defer close(waitCh)
			defer d.StopAll(t.Context())
			d.HealthTimeout = 20 * time.Millisecond
			d.HealthInterval = time.Millisecond
			mux := (&API{Deployer: d, Store: d.Store}).Mux()

			var bridges []int
			d.EnsureBridge = func(idx int) (string, string, error) {
				// The owner must be persisted before even the first boot.
				if owner, err := d.Store.AppOwner("app"); err != nil || owner != tc.owner {
					t.Fatalf("owner before boot = %q, err = %v, want %q", owner, err, tc.owner)
				}
				bridges = append(bridges, idx)
				return fakeEnsureBridge(idx)
			}

			create := fmt.Sprintf(`{"image":"img:1","owner":%q,"config":"app='app'\n[[services]]\ninternal_port=8080"}`, tc.owner)
			w := call(mux, http.MethodPost, "/apps/app/deploy", create)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "\nok ") {
				t.Fatalf("create returned %d %s", w.Code, w.Body.String())
			}
			if len(bridges) != 1 || (bridges[0] == 0) != (tc.owner == "") {
				t.Fatalf("unexpected bridges %v for owner %q", bridges, tc.owner)
			}

			// The panel sends the admin's login without a tenant scope header.
			d.Checker = &fakeChecker{healthy: tc.healthy}
			w = call(mux, http.MethodPost, "/apps/app/deploy", `{"image":"img:2","owner":"admin"}`)
			want := "\nok "
			if !tc.healthy {
				want = "error: health check never passed"
			}
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
				t.Fatalf("redeploy returned %d %s, want %q", w.Code, w.Body.String(), want)
			}
			if owner, err := d.Store.AppOwner("app"); err != nil || owner != tc.owner {
				t.Fatalf("owner after redeploy = %q, err = %v, want %q", owner, err, tc.owner)
			}
			if len(bridges) != 2 || bridges[1] != bridges[0] {
				t.Fatalf("redeploy changed bridge: %v", bridges)
			}
			if idx, err := d.subnetForApp("app"); err != nil || idx != bridges[0] {
				t.Fatalf("subnet after redeploy = %d, err = %v, want %d", idx, err, bridges[0])
			}
		})
	}
}
