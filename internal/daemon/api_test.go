package daemon

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iagocavalcante/oakberryio/internal/cfdns"
	"github.com/iagocavalcante/oakberryio/internal/metrics"
	"github.com/iagocavalcante/oakberryio/internal/tunnel"
)

// TestAPIRejectsInvalidAppName covers HIGH #10: every handler reading
// {name} from the URL must reject a name that isn't a valid app name before
// using it to build a filesystem path or SQL lookup. handleMachines is
// exercised directly here; the other handlers share the exact same
// appconfig.ValidName guard added right after r.PathValue("name").
func TestAPIRejectsInvalidAppName(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	api := &API{Deployer: d, Store: d.Store}

	mux := api.Mux()
	req := httptest.NewRequest(http.MethodGet, "/apps/BadName/machines", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusBadRequest, w.Body.String())
	}
}

// TestHandleScaleRejectsBothFieldsZero: a scale request that changes
// nothing would still reboot the app for no reason, so handleScale must
// reject it before calling Deployer.Scale.
func TestHandleScaleRejectsBothFieldsZero(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	api := &API{Deployer: d, Store: d.Store}
	if err := d.Store.UpsertApp("hello", "{}"); err != nil {
		t.Fatalf("upsert app: %v", err)
	}

	mux := api.Mux()
	req := httptest.NewRequest(http.MethodPost, "/apps/hello/scale", strings.NewReader(`{"memory_mb":0,"cpus":0}`))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusBadRequest, w.Body.String())
	}
}

// TestHandleListSecretsReturnsSortedKeysOnly ensures the wire response for
// GET .../secrets never leaks ciphertext or plaintext values.
func TestHandleListSecretsReturnsSortedKeysOnly(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	api := &API{Deployer: d, Store: d.Store}
	if err := d.Store.UpsertApp("hello", "{}"); err != nil {
		t.Fatalf("upsert app: %v", err)
	}
	if err := d.Store.PutSecret("hello", "ZKEY", []byte("super-secret-ciphertext")); err != nil {
		t.Fatalf("put secret: %v", err)
	}
	if err := d.Store.PutSecret("hello", "AKEY", []byte("another-ciphertext")); err != nil {
		t.Fatalf("put secret: %v", err)
	}

	mux := api.Mux()
	req := httptest.NewRequest(http.MethodGet, "/apps/hello/secrets", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "ciphertext") {
		t.Fatalf("response leaked secret value: %s", w.Body.String())
	}
	if w.Body.String() != `["AKEY","ZKEY"]`+"\n" {
		t.Fatalf("body = %q, want sorted key names only", w.Body.String())
	}
}

// insertRunningMachine records app's release+machine rows and marks the
// machine running with pid, for tests that need a running machine to show
// up in Store.RunningMachines() (handleMetrics' join).
func insertRunningMachine(t *testing.T, d *Deployer, app string, pid int) string {
	t.Helper()
	if err := d.Store.UpsertApp(app, "{}"); err != nil {
		t.Fatalf("upsert app: %v", err)
	}
	releaseID, err := d.Store.InsertRelease(app, "img:1", "/rootfs.ext4", "{}", "[]", "/")
	if err != nil {
		t.Fatalf("insert release: %v", err)
	}
	id := app + "-m1"
	if _, err := d.Store.AllocAndInsertMachine(id, app, releaseID, "oak-"+id, 0); err != nil {
		t.Fatalf("alloc and insert machine: %v", err)
	}
	if err := d.Store.SetMachineState(id, "running", pid); err != nil {
		t.Fatalf("set machine state: %v", err)
	}
	return id
}

// TestHandleDashboardIsExemptFromAuth: GET /dashboard must be reachable
// with no bearer token at all, since a plain browser navigation can't send
// one -- see AuthMiddleware's doc comment.
func TestHandleDashboardIsExemptFromAuth(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	api := &API{Deployer: d, Store: d.Store, Token: "secret", Metrics: &metricsHolder{}}

	req := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	w := httptest.NewRecorder()
	api.AuthMiddleware(api.Mux()).ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("content-type = %q, want text/html", ct)
	}
	if !strings.Contains(w.Body.String(), "<title>") {
		t.Fatalf("body doesn't look like the dashboard page: %s", w.Body.String())
	}
}

// TestHandleMetricsRequiresAuth: unlike /dashboard, the data endpoint stays
// behind the bearer token even though both are served from the same mux.
func TestHandleMetricsRequiresAuth(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	api := &API{Deployer: d, Store: d.Store, Token: "secret", Metrics: &metricsHolder{}}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	api.AuthMiddleware(api.Mux()).ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusUnauthorized)
	}
}

// TestHandleMetricsJoinsStoreAndSnapshot exercises the wire shape of
// GET /metrics: host metrics from the published snapshot, and one entry per
// running machine joining the store's id/app/ip/pid/state with that
// machine's sampled cpu/mem from the snapshot.
func TestHandleMetricsJoinsStoreAndSnapshot(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	id := insertRunningMachine(t, d, "hello", 4321)

	mh := &metricsHolder{}
	mh.set(metrics.Snapshot{
		Host: metrics.HostMetrics{CPUPct: 12.5, VMCount: 1},
		Machines: map[string]metrics.MachineMetrics{
			id: {CPUPct: 33.3, MemBytes: 2048},
		},
	})
	api := &API{Deployer: d, Store: d.Store, Metrics: mh}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	api.Mux().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
	}

	var body struct {
		Host     metrics.HostMetrics `json:"host"`
		Machines []metricsMachine    `json:"machines"`
	}
	if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body.Host.CPUPct != 12.5 {
		t.Errorf("host cpu_pct = %v, want 12.5", body.Host.CPUPct)
	}
	if len(body.Machines) != 1 {
		t.Fatalf("machines = %+v, want exactly one", body.Machines)
	}
	m := body.Machines[0]
	if m.ID != id || m.App != "hello" || m.PID != 4321 || m.State != "running" {
		t.Errorf("machine = %+v, want id=%s app=hello pid=4321 state=running", m, id)
	}
	if m.CPUPct != 33.3 || m.MemBytes != 2048 {
		t.Errorf("machine metrics = %+v, want cpu_pct=33.3 mem_bytes=2048", m)
	}
}

// TestHandleAppsPlainReturnsStringSlice locks in the wire contract the CLI
// depends on (internal/cli/client.go's Client.Apps decodes a bare
// []string): adding owner to the store must not change GET /apps without
// ?detail=1.
func TestHandleAppsPlainReturnsStringSlice(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	api := &API{Deployer: d, Store: d.Store}
	if err := d.Store.UpsertApp("b", "{}"); err != nil {
		t.Fatalf("upsert app b: %v", err)
	}
	if err := d.Store.UpsertApp("a", "{}"); err != nil {
		t.Fatalf("upsert app a: %v", err)
	}
	if err := d.Store.SetAppOwner("a", "alice"); err != nil {
		t.Fatalf("set owner: %v", err)
	}

	mux := api.Mux()
	req := httptest.NewRequest(http.MethodGet, "/apps", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
	}
	if want := `["a","b"]` + "\n"; w.Body.String() != want {
		t.Fatalf("body = %q, want %q", w.Body.String(), want)
	}
}

// TestHandleAppsDetailReturnsOwners covers GET /apps?detail=1's wire shape:
// [{"name":"...","owner":"..."}], sorted by name, owner "" when unset.
func TestHandleAppsDetailReturnsOwners(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	api := &API{Deployer: d, Store: d.Store}
	if err := d.Store.UpsertApp("b", "{}"); err != nil {
		t.Fatalf("upsert app b: %v", err)
	}
	if err := d.Store.UpsertApp("a", "{}"); err != nil {
		t.Fatalf("upsert app a: %v", err)
	}
	if err := d.Store.SetAppOwner("a", "alice"); err != nil {
		t.Fatalf("set owner: %v", err)
	}

	mux := api.Mux()
	req := httptest.NewRequest(http.MethodGet, "/apps?detail=1", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
	}
	if want := `[{"name":"a","owner":"alice","url":"","domain_count":0},{"name":"b","owner":"","url":"","domain_count":0}]` + "\n"; w.Body.String() != want {
		t.Fatalf("body = %q, want %q", w.Body.String(), want)
	}
}

// TestHandleDeployRecordsOwnerOnCreateNotOnRedeploy exercises the create-only
// owner contract through the actual HTTP handler: a first deploy's "owner"
// field is recorded, and a redeploy with a different (or absent) owner
// leaves it untouched.
func TestHandleDeployRecordsOwnerOnCreateNotOnRedeploy(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{waitCh: make(chan error)}, &fakeChecker{healthy: true})
	api := &API{Deployer: d, Store: d.Store}
	mux := api.Mux()

	deploy := func(body string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/apps/hello/deploy", strings.NewReader(body))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("deploy status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "\nok ") {
			t.Fatalf("deploy did not report ok: %s", w.Body.String())
		}
		return w.Body.String()
	}

	deploy(`{"image":"img:1","config":"app = \"hello\"","owner":"alice"}`)
	if owner, err := d.Store.AppOwner("hello"); err != nil || owner != "alice" {
		t.Fatalf("owner after create = %q, err %v, want alice", owner, err)
	}

	deploy(`{"image":"img:2","owner":"bob"}`)
	if owner, err := d.Store.AppOwner("hello"); err != nil || owner != "alice" {
		t.Fatalf("owner after redeploy = %q, err %v, want unchanged alice", owner, err)
	}
}

// domainsAPI returns the API over domainsDeployer's fixture (apps "hello"
// and "other", DNS fake with zone foo.com).
func domainsAPI(t *testing.T) (http.Handler, *Deployer, *fakeDNS) {
	t.Helper()
	d, dns, _ := domainsDeployer(t, "foo.com", "misesnag.app")
	return (&API{Deployer: d, Store: d.Store}).Mux(), d, dns
}

func call(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestDomainEndpointStatuses(t *testing.T) {
	h, d, dns := domainsAPI(t)
	d.StaticRoutes = []tunnel.Route{{Hostname: "panel.example.com", Service: "http://127.0.0.1:1"}}
	dns.records["elsewhere.foo.com"] = &cfdns.Record{ID: "rx", Type: "A", Name: "elsewhere.foo.com", Content: "1.2.3.4"}
	_ = d.Store.AddAppDomain("hello", "elsewhere.foo.com")

	cases := []struct {
		name         string
		method, path string
		body         string
		want         int
	}{
		{"list bad app name", "GET", "/apps/BadName/domains", "", 400},
		{"list unknown app", "GET", "/apps/ghost/domains", "", 404},
		{"list ok", "GET", "/apps/hello/domains", "", 200},
		{"add bad name", "POST", "/apps/BadName/domains", `{"hostname":"foo.com"}`, 400},
		{"add bad json", "POST", "/apps/hello/domains", `{`, 400},
		{"add invalid hostname", "POST", "/apps/hello/domains", `{"hostname":"nope"}`, 400},
		{"add unknown app", "POST", "/apps/ghost/domains", `{"hostname":"foo.com"}`, 404},
		{"add reserved", "POST", "/apps/hello/domains", `{"hostname":"oakberryio.example.com"}`, 409},
		{"add reserved static", "POST", "/apps/hello/domains", `{"hostname":"panel.example.com"}`, 409},
		{"add served by other app", "POST", "/apps/hello/domains", `{"hostname":"other.com"}`, 409},
		{"add ok", "POST", "/apps/hello/domains", `{"hostname":"foo.com"}`, 201},
		{"delete bad name", "DELETE", "/apps/BadName/domains/foo.com", "", 400},
		{"delete unknown host", "DELETE", "/apps/hello/domains/nope.com", "", 404},
		{"delete unknown app", "DELETE", "/apps/ghost/domains/foo.com", "", 404},
		{"delete oak.toml host", "DELETE", "/apps/hello/domains/misesnag.app", "", 409},
		{"delete default host", "DELETE", "/apps/hello/domains/hello.example.com", "", 409},
		{"delete ok", "DELETE", "/apps/hello/domains/foo.com", "", 200},
		{"dns bad name", "POST", "/apps/BadName/domains/foo.com/dns", `{"replace":false}`, 400},
		{"dns bad json", "POST", "/apps/hello/domains/misesnag.app/dns", `nope`, 400},
		{"dns unknown host", "POST", "/apps/hello/domains/nope.com/dns", `{"replace":false}`, 404},
		{"dns default host", "POST", "/apps/hello/domains/hello.example.com/dns", `{"replace":false}`, 409},
		{"dns elsewhere without replace", "POST", "/apps/hello/domains/elsewhere.foo.com/dns", `{"replace":false}`, 409},
		{"dns elsewhere with replace", "POST", "/apps/hello/domains/elsewhere.foo.com/dns", `{"replace":true}`, 200},
		{"dns create", "POST", "/apps/hello/domains/misesnag.app/dns", `{"replace":false}`, 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := call(h, c.method, c.path, c.body)
			if w.Code != c.want {
				t.Fatalf("status = %d, want %d; body: %s", w.Code, c.want, w.Body.String())
			}
		})
	}
}

func TestDomainEndpointDNSOffIs503(t *testing.T) {
	h, d, _ := domainsAPI(t)
	d.DNS = nil
	if w := call(h, "POST", "/apps/hello/domains/misesnag.app/dns", `{"replace":false}`); w.Code != 503 {
		t.Fatalf("status = %d, want 503; body: %s", w.Code, w.Body.String())
	}
	d.DNS = newFakeDNS()
	d.TunnelID = ""
	if w := call(h, "POST", "/apps/hello/domains/misesnag.app/dns", `{"replace":false}`); w.Code != 503 {
		t.Fatalf("tunnel unset: status = %d, want 503; body: %s", w.Code, w.Body.String())
	}
}

func TestDomainEndpointBodies(t *testing.T) {
	h, d, dns := domainsAPI(t)
	_ = d.Store.AddAppDomain("hello", "foo.com")
	dns.put("misesnag.app", tunnelTarget, cfdns.ManagedComment, "r1")

	w := call(h, "GET", "/apps/hello/domains", "")
	var list []DomainInfo
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v; body %s", err, w.Body.String())
	}
	if len(list) != 3 || list[0].Source != "default" || list[1].DNS.Status != "ok" || list[2].DNS.Status != "missing" {
		t.Fatalf("list = %+v", list)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type = %q", ct)
	}

	w = call(h, "POST", "/apps/hello/domains", `{"hostname":"x.example.com"}`)
	var added DomainInfo
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &added) != nil || added.Hostname != "x.example.com" || added.Source != "panel" {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}

	// The wire shape the panel is built against.
	w = call(h, "DELETE", "/apps/hello/domains/foo.com", "")
	var raw map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode delete: %v", err)
	}
	for _, k := range []string{"hostname", "url", "source", "dns"} {
		if _, ok := raw[k]; !ok {
			t.Fatalf("delete body lacks %q: %s", k, w.Body.String())
		}
	}
	dnsObj := raw["dns"].(map[string]any)
	if _, ok := dnsObj["status"]; !ok {
		t.Fatalf("dns lacks status: %s", w.Body.String())
	}
	if _, ok := dnsObj["managed"]; !ok {
		t.Fatalf("dns lacks managed: %s", w.Body.String())
	}
}

func TestPointDNSCloudflareFailureIs500(t *testing.T) {
	h, _, dns := domainsAPI(t)
	dns.zoneErr = errors.New("cloudflare says no")
	w := call(h, "POST", "/apps/hello/domains/misesnag.app/dns", `{"replace":false}`)
	if w.Code != 500 || !strings.Contains(w.Body.String(), "cloudflare says no") {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
}

func TestAppsDetailIncludesURLAndDomainCount(t *testing.T) {
	h, d, _ := domainsAPI(t)
	_ = d.Store.AddAppDomain("hello", "foo.com")
	_ = d.Store.AddAppDomain("hello", "bar.io")

	w := call(h, "GET", "/apps?detail=1", "")
	var apps []struct {
		Name        string `json:"name"`
		Owner       string `json:"owner"`
		URL         string `json:"url"`
		DomainCount int    `json:"domain_count"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &apps); err != nil {
		t.Fatalf("decode: %v; body %s", err, w.Body.String())
	}
	got := map[string]int{}
	urls := map[string]string{}
	for _, a := range apps {
		got[a.Name] = a.DomainCount
		urls[a.Name] = a.URL
	}
	// hello: misesnag.app (oak.toml) + foo.com + bar.io (panel).
	if got["hello"] != 3 || got["other"] != 1 {
		t.Fatalf("domain counts = %v", got)
	}
	if urls["hello"] != "https://hello.example.com" {
		t.Fatalf("url = %q", urls["hello"])
	}

	// Plain list is unchanged: the CLI depends on it.
	w = call(h, "GET", "/apps", "")
	if want := `["hello","other"]` + "\n"; w.Body.String() != want {
		t.Fatalf("plain /apps = %q, want %q", w.Body.String(), want)
	}
}

// TestAppsDetailSurvivesUnreadableConfig: domain_count needs each app's
// parsed config, but one bad row must not fail the whole listing (it
// couldn't before domain_count existed). The app is listed with a count of 0.
func TestAppsDetailSurvivesUnreadableConfig(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	d.Domain = "example.com"
	api := &API{Deployer: d, Store: d.Store}
	if err := d.Store.UpsertApp("broken", "not json"); err != nil {
		t.Fatalf("upsert app: %v", err)
	}

	w := httptest.NewRecorder()
	api.Mux().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/apps?detail=1", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var got []struct {
		Name        string `json:"name"`
		URL         string `json:"url"`
		DomainCount int    `json:"domain_count"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 1 || got[0].Name != "broken" || got[0].URL != "https://broken.example.com" || got[0].DomainCount != 0 {
		t.Fatalf("got %+v, want broken listed with its URL and domain_count 0", got)
	}
}
