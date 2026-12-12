package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/iagocavalcante/oakberryio/internal/metrics"
)

func panelCall(h http.Handler, method, path, body string, headers http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header = headers
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestPanelScopeRejectedBeforeAccess(t *testing.T) {
	h := (&API{}).Mux() // malformed input must not reach storage
	for _, headers := range []http.Header{
		{"X-Oak-User": {""}}, {"X-Oak-Admin": {""}},
		{"X-Oak-User": {" "}}, {"X-Oak-Admin": {" alice"}},
		{"X-Oak-User": {"alice", "alice"}}, {"X-Oak-Admin": {"admin", "bob"}},
		{"X-Oak-User": {"alice"}, "x-oak-user": {"bob"}},
		{"X-Oak-User": {"alice"}, "X-Oak-Admin": {"alice"}},
		{"X-Oak-User": {"alice,bob"}}, {"X-Oak-Admin": {"bad--login"}},
		{"X-Oak-User": {"-alice"}}, {"X-Oak-Admin": {"alice-"}},
		{"X-Oak-User": {strings.Repeat("a", 40)}}, {"X-Oak-Admin": nil},
	} {
		for _, path := range []string{"/apps", "/apps?detail=1", "/metrics", "/apps/hello/access", "/apps/hello/machines"} {
			if w := panelCall(h, "GET", path, "", headers); w.Code != 400 {
				t.Errorf("%v GET %s = %d, want 400", headers, path, w.Code)
			}
		}
		if w := panelCall(h, "POST", "/apps/hello/deploy", "{}", headers); w.Code != 400 {
			t.Errorf("%v deploy = %d, want 400", headers, w.Code)
		}
	}
}

func TestPanelVisibility(t *testing.T) {
	d := testDeployer(t, &fakeRuntime{}, &fakeChecker{healthy: true})
	mh := &metricsHolder{}
	h := (&API{Store: d.Store, Deployer: d, Metrics: mh}).Mux()
	for app, owner := range map[string]string{"mine": "Alice-1", "legacy": "", "other": "bob"} {
		insertRunningMachine(t, d, app, 123)
		if err := d.Store.SetAppOwner(app, owner); err != nil {
			t.Fatal(err)
		}
	}
	mh.set(metrics.Snapshot{
		Host:     metrics.HostMetrics{VMCount: 3},
		Machines: map[string]metrics.MachineMetrics{"mine-m1": {CPUPct: 37}, "other-m1": {CPUPct: 91}},
	})
	all := []string{"legacy", "mine", "other"}
	for _, tc := range []struct {
		name    string
		headers http.Header
		apps    []string
		host    bool
	}{
		{"owner", http.Header{"X-Oak-User": {"Alice-1"}}, []string{"mine"}, false},
		{"no apps", http.Header{"X-Oak-User": {"carol"}}, []string{}, false},
		{"admin", http.Header{"X-Oak-Admin": {"admin"}}, all, true},
		{"operator", nil, all, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			get := func(path string, out any) {
				t.Helper()
				w := panelCall(h, "GET", path, "", tc.headers)
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), out) != nil {
					t.Fatalf("GET %s = %d %s", path, w.Code, w.Body)
				}
			}
			var plain []string
			get("/apps", &plain)
			if plain == nil || !slices.Equal(plain, tc.apps) {
				t.Fatalf("apps = %#v, want %#v", plain, tc.apps)
			}
			var detail []appDetail
			get("/apps?detail=1", &detail)
			if detail == nil || len(detail) != len(tc.apps) {
				t.Fatalf("apps?detail = %#v", detail)
			}
			for i, app := range detail {
				if app.Name != tc.apps[i] || (!tc.host && app.Owner != "Alice-1") {
					t.Errorf("unexpected app %+v", app)
				}
			}
			var body struct {
				Host     json.RawMessage
				Machines []metricsMachine
			}
			get("/metrics", &body)
			if (body.Host != nil) != tc.host || body.Machines == nil || len(body.Machines) != len(tc.apps) {
				t.Fatalf("unexpected metrics host %s, machines %#v", body.Host, body.Machines)
			}
			for _, machine := range body.Machines {
				if !slices.Contains(tc.apps, machine.App) || (machine.App == "mine" && machine.CPUPct != 37) {
					t.Errorf("unexpected machine %+v", machine)
				}
			}
		})
	}
}

func TestPanelAccessAndReservedNames(t *testing.T) {
	h, d, _ := domainsAPI(t)
	if err := d.Store.SetAppOwner("hello", "alice"); err != nil {
		t.Fatal(err)
	}
	if err := d.Store.PutSecret("prepared", "TOKEN", []byte("encrypted")); err != nil {
		t.Fatal(err)
	}
	if err := d.Store.CreateVolume("prepared-vol", "data", "/vol/data", 1); err != nil {
		t.Fatal(err)
	}
	alice := http.Header{"X-Oak-User": {"alice"}}
	admin := http.Header{"X-Oak-Admin": {"admin"}}
	for _, tc := range []struct {
		headers http.Header
		app     string
		want    int
	}{
		{alice, "hello", 204},
		{http.Header{"X-Oak-User": {"bob"}}, "hello", 403},
		{alice, "other", 403}, // legacy, no owner
		{admin, "other", 204},
		{admin, "hello", 204},
		{nil, "hello", 204},
		{alice, "unused", 200},
		{admin, "unused", 200},
		{alice, "BadName", 400},
		{admin, "BadName", 400},
		{alice, "prepared", 403},
		{alice, "prepared-vol", 403},
		{admin, "prepared", 200},
	} {
		w := panelCall(h, "GET", "/apps/"+tc.app+"/access", "", tc.headers)
		if w.Code != tc.want || (tc.want == 200 && strings.TrimSpace(w.Body.String()) != `{"exists":false}`) || (tc.want == 204 && w.Body.Len() != 0) {
			t.Errorf("%v %s access = %d %s, want %d", tc.headers, tc.app, w.Code, w.Body, tc.want)
		}
	}
	for _, app := range []string{"prepared", "prepared-vol"} {
		for _, action := range []string{"build", "deploy"} {
			if w := panelCall(h, "POST", "/apps/"+app+"/"+action, "{}", alice); w.Code != 403 {
				t.Errorf("%s %s = %d, want 403", app, action, w.Code)
			}
		}
	}
	if w := call(h, "GET", "/apps/prepared/secrets", ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `["TOKEN"]` {
		t.Fatalf("operator list = %d %s", w.Code, w.Body)
	}
}

func TestPanelAppRoutesAndDomains(t *testing.T) {
	h, d, dns := domainsAPI(t)
	if err := d.Store.SetAppOwner("hello", "alice"); err != nil {
		t.Fatal(err)
	}
	alice := http.Header{"X-Oak-User": {"alice"}}
	bob := http.Header{"X-Oak-User": {"bob"}}
	admin := http.Header{"X-Oak-Admin": {"admin"}}
	for _, route := range []string{
		"GET /machines", "GET /logs", "GET /secrets", "GET /domains",
		"POST /deploy", "POST /build", "POST /restart", "POST /scale", "POST /ssh", "POST /volumes",
		"PUT /secrets", "DELETE /secrets", "DELETE ",
		"POST /domains", "DELETE /domains/foo.com", "POST /domains/foo.com/dns",
	} {
		method, path, _ := strings.Cut(route, " ")
		headers := bob
		if strings.HasPrefix(path, "/domains") && method != "GET" {
			headers = alice
		}
		if w := panelCall(h, method, "/apps/hello"+path, "{}", headers); w.Code != 403 {
			t.Errorf("%s returned %d %s", route, w.Code, w.Body)
		}
	}
	if calls := dns.callLog(); len(calls) > 0 {
		t.Fatalf("DNS requests made for unauthorized callers: %v", calls)
	}
	for _, headers := range []http.Header{alice, admin} {
		w := panelCall(h, "GET", "/apps/hello/domains", "", headers)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "misesnag.app") {
			t.Fatalf("domains = %d %s", w.Code, w.Body)
		}
	}
	if w := panelCall(h, "POST", "/apps/hello/domains", `{"hostname":"foo.com"}`, admin); w.Code != 201 {
		t.Fatalf("admin domain creation = %d %s", w.Code, w.Body)
	}
}

func TestPanelAdminIdentityOnNewDeploy(t *testing.T) {
	waitCh := make(chan error)
	d := testDeployer(t, &fakeRuntime{waitCh: waitCh}, &fakeChecker{healthy: true})
	defer close(waitCh)
	defer d.StopAll(t.Context())
	h := (&API{Store: d.Store, Deployer: d}).Mux()
	w := panelCall(h, "POST", "/apps/newapp/deploy", `{"owner":"forged","image":"img:1","config":"app='newapp'"}`, http.Header{"X-Oak-Admin": {"admin"}})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "\nok ") {
		t.Fatalf("admin deploy = %d %s", w.Code, w.Body)
	}
	if owner, err := d.Store.AppOwner("newapp"); err != nil || owner != "admin" {
		t.Fatalf("owner = %q, err = %v", owner, err)
	}
}

func TestPanelRedeployKeepsAdminDomains(t *testing.T) {
	waitCh := make(chan error)
	d := testDeployer(t, &fakeRuntime{waitCh: waitCh}, &fakeChecker{healthy: true})
	defer close(waitCh)
	defer d.StopAll(t.Context())
	d.Domain = "example.org"
	h := (&API{Store: d.Store, Deployer: d}).Mux()
	if err := d.Store.UpsertAppWithOwner("hello", `{"App":"hello","Domains":["admin.example.com"]}`, "alice"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		domains string
		want    int
	}{
		{"domains=['changed.example.com']", 403},
		{"domains=[]", 403},
		{"", 200},
		{"domains=['admin.example.com']", 403},
	} {
		body, _ := json.Marshal(map[string]string{"image": "nginx", "config": "app='hello'\n" + tc.domains})
		w := panelCall(h, "POST", "/apps/hello/deploy", string(body), http.Header{"X-Oak-User": {"alice"}})
		if w.Code != tc.want || (tc.want == 200 && !strings.Contains(w.Body.String(), "\nok ")) {
			t.Fatalf("redeploy with %q returned %d %s, want %d", tc.domains, w.Code, w.Body, tc.want)
		}
		if cfg, err := d.appConfig("hello"); err != nil || !slices.Equal(cfg.Domains, []string{"admin.example.com"}) {
			t.Fatalf("domains changed on redeploy: %+v, %v", cfg, err)
		}
	}
}
