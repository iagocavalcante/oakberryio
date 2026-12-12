package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPanelDeployScope(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{waitCh: make(chan error)}, &fakeChecker{healthy: true})
	d.Registry = "localhost:5000"
	d.Domain = "example.org"
	api := &API{Deployer: d, Store: d.Store}
	mux := api.Mux()
	deploy := func(user, app, image, extra string, want int) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"owner": "forged", "image": image, "config": "app='" + app + "'\n" + extra})
		req := httptest.NewRequest(http.MethodPost, "/apps/"+app+"/deploy", strings.NewReader(string(body)))
		req.Header.Set("X-Oak-User", user)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != want || (want == 200 && !strings.Contains(w.Body.String(), "ok ")) {
			t.Fatalf("%s deploy %s: got %d %s, want %d", user, app, w.Code, w.Body.String(), want)
		}
	}
	aliceImage := d.imagePrefix("app", "alice") + "42"
	deploy("bob", "app", aliceImage, "", 403)
	deploy("alice", "app", "nginx", "Domains=['panel.example.org']", 403)
	deploy("alice", "oakberryio", "nginx", "", 403)
	// While Alice's first deploy is still booting, Bob can deploy another
	// name, but a second writer to Alice's name must get a conflict.
	var bridges []int
	d.EnsureBridge = func(idx int) (string, string, error) {
		bridges = append(bridges, idx)
		if len(bridges) == 1 {
			deploy("bob", "app", "nginx", "", 409)
			deploy("bob", "other", "nginx", "", 200)
		}
		return fakeEnsureBridge(idx)
	}
	deploy("alice", "app", aliceImage, "", 200)
	if len(bridges) != 2 || bridges[0] == 0 || bridges[1] == 0 || bridges[0] == bridges[1] {
		t.Fatalf("expected separate tenant bridges on first boot, got %v", bridges)
	}
	deploy("bob", "app", "nginx", "", 403)
	deploy("alice", "app", aliceImage, "", 200)
	if owner, err := d.Store.AppOwner("app"); err != nil || owner != "alice" {
		t.Fatalf("owner=%q err=%v", owner, err)
	}
}

func TestDestroyPreservesSimilarVolumeNames(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	dir := filepath.Join(d.DataDir, "volumes")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, app := range []string{"site", "site-api"} {
		if err := d.Store.UpsertApp(app, "{}"); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, app+"-data.img")
		if err := os.WriteFile(path, []byte(app), 0600); err != nil {
			t.Fatal(err)
		}
		if err := d.Store.CreateVolume(app, "data", path, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Destroy(context.Background(), "site"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "site-data.img")); !os.IsNotExist(err) {
		t.Fatal("owned file was not removed")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "site-api-data.img")); err != nil || string(data) != "site-api" {
		t.Fatal("other volume changed")
	}
}
