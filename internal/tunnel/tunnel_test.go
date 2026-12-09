package tunnel

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRenderGoldenTwoRoutes(t *testing.T) {
	got := Render("abc-123", "/etc/cloudflared/abc-123.json", []Route{
		{Hostname: "hello.apps.example.com", Service: "http://10.200.0.2:8080"},
		{Hostname: "oak.apps.example.com", Service: "http://127.0.0.1:7000"},
	})

	want := "tunnel: abc-123\n" +
		"credentials-file: /etc/cloudflared/abc-123.json\n" +
		"ingress:\n" +
		"  - hostname: hello.apps.example.com\n" +
		"    service: http://10.200.0.2:8080\n" +
		"  - hostname: oak.apps.example.com\n" +
		"    service: http://127.0.0.1:7000\n" +
		"  - service: http_status:404\n"

	if string(got) != want {
		t.Fatalf("Render() =\n%s\nwant\n%s", got, want)
	}
}

func TestRenderEmptyRoutesStillHasCatchAll(t *testing.T) {
	got := Render("t", "creds.json", nil)
	want := "tunnel: t\ncredentials-file: creds.json\ningress:\n  - service: http_status:404\n"
	if string(got) != want {
		t.Fatalf("Render() = %q, want %q", got, want)
	}
}

// stubRestart replaces restartUnit with fn for the duration of the test.
func stubRestart(t *testing.T, fn func(string) error) {
	t.Helper()
	orig := restartUnit
	restartUnit = fn
	t.Cleanup(func() { restartUnit = orig })
}

func TestApplyWritesAtomicallyAndRestartsUnitsInOrder(t *testing.T) {
	var calls []string
	stubRestart(t, func(u string) error { calls = append(calls, u); return nil })

	path := filepath.Join(t.TempDir(), "config.yml")
	data := []byte("tunnel: t\n")
	if err := Apply(path, data, []Connector{{Unit: "a@1"}, {Unit: "a@2"}}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if want := []string{"a@1", "a@2"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("restarts = %v, want %v", calls, want)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(got) != string(data) {
		t.Fatalf("file content = %q, want %q", got, data)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp file %s.tmp should not remain", path)
	}
}

func TestApplyStopsAtFirstRestartFailure(t *testing.T) {
	var calls []string
	stubRestart(t, func(u string) error {
		calls = append(calls, u)
		return errors.New("boom")
	})

	path := filepath.Join(t.TempDir(), "config.yml")
	err := Apply(path, []byte("tunnel: t\n"), []Connector{{Unit: "a@1"}, {Unit: "a@2"}})
	if err == nil {
		t.Fatal("want error")
	}
	if !errors.Is(err, ErrRestart) {
		t.Fatalf("err = %v, want errors.Is(err, ErrRestart)", err)
	}
	if !strings.Contains(err.Error(), "a@1") {
		t.Fatalf("err = %q, want it to name the failed unit a@1", err)
	}
	if want := []string{"a@1"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("restarts = %v, want only %v", calls, want)
	}
}

func TestApplyEmptyUnitsIsError(t *testing.T) {
	called := false
	stubRestart(t, func(string) error { called = true; return nil })

	if err := Apply(filepath.Join(t.TempDir(), "config.yml"), []byte("x"), nil); err == nil {
		t.Fatal("want error for empty units")
	}
	if called {
		t.Fatal("no restart should be attempted")
	}
}

// readyServer serves a /ready endpoint that answers each request from
// replies in order (the last reply repeats), and logs every poll to events.
type events struct {
	mu  sync.Mutex
	log []string
}

func (e *events) add(s string) { e.mu.Lock(); e.log = append(e.log, s); e.mu.Unlock() }
func (e *events) snapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.log...)
}

type reply struct {
	code int
	body string
}

func readyServer(t *testing.T, ev *events, name string, replies []reply) string {
	t.Helper()
	var mu sync.Mutex
	i := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		r := replies[min(i, len(replies)-1)]
		i++
		mu.Unlock()
		ev.add(fmt.Sprintf("poll %s %s", name, r.body))
		w.WriteHeader(r.code)
		fmt.Fprint(w, r.body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func fastPolling(t *testing.T, timeout time.Duration) {
	t.Helper()
	oi, ot := readyPollInterval, readyTimeout
	readyPollInterval, readyTimeout = 5*time.Millisecond, timeout
	t.Cleanup(func() { readyPollInterval, readyTimeout = oi, ot })
}

func ready(n int) reply {
	return reply{200, fmt.Sprintf(`{"status":200,"readyConnections":%d}`, n)}
}

func TestApplyWaitsForFullConnectionsBeforeNextConnector(t *testing.T) {
	fastPolling(t, 5*time.Second)
	ev := &events{}
	stubRestart(t, func(u string) error { ev.add("restart " + u); return nil })
	u1 := readyServer(t, ev, "1", []reply{ready(1), ready(2), ready(4)})
	u2 := readyServer(t, ev, "2", []reply{ready(4)})

	err := Apply(filepath.Join(t.TempDir(), "c.yml"), []byte("x"),
		[]Connector{{Unit: "a@1", ReadyURL: u1}, {Unit: "a@2", ReadyURL: u2}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	want := []string{
		"restart a@1",
		`poll 1 {"status":200,"readyConnections":1}`,
		`poll 1 {"status":200,"readyConnections":2}`,
		`poll 1 {"status":200,"readyConnections":4}`,
		"restart a@2",
		`poll 2 {"status":200,"readyConnections":4}`,
	}
	if got := ev.snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("events =\n%v\nwant\n%v", got, want)
	}
}

func TestApplyReadinessTimeoutStopsRollout(t *testing.T) {
	fastPolling(t, 100*time.Millisecond)
	ev := &events{}
	stubRestart(t, func(u string) error { ev.add("restart " + u); return nil })
	u1 := readyServer(t, ev, "1", []reply{ready(1)})
	u2 := readyServer(t, ev, "2", []reply{ready(4)})

	err := Apply(filepath.Join(t.TempDir(), "c.yml"), []byte("x"),
		[]Connector{{Unit: "a@1", ReadyURL: u1}, {Unit: "a@2", ReadyURL: u2}})
	if !errors.Is(err, ErrRestart) {
		t.Fatalf("err = %v, want ErrRestart", err)
	}
	if !strings.Contains(err.Error(), "a@1") || !strings.Contains(err.Error(), "1") {
		t.Fatalf("err = %q, want unit a@1 and last readyConnections", err)
	}
	for _, e := range ev.snapshot() {
		if strings.Contains(e, "a@2") || strings.HasPrefix(e, "poll 2") {
			t.Fatalf("connector 2 touched: %v", ev.snapshot())
		}
	}
}

func TestApplyRetriesThroughBadReadyResponses(t *testing.T) {
	fastPolling(t, 5*time.Second)
	ev := &events{}
	stubRestart(t, func(u string) error { return nil })
	url := readyServer(t, ev, "1", []reply{
		{503, `{"status":503,"readyConnections":0}`},
		{200, "not json"},
		ready(3),
		ready(4),
	})
	err := Apply(filepath.Join(t.TempDir(), "c.yml"), []byte("x"), []Connector{{Unit: "a@1", ReadyURL: url}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if n := len(ev.snapshot()); n != 4 {
		t.Fatalf("polls = %d, want 4", n)
	}
}

func TestApplyEmptyReadyURLSkipsHTTP(t *testing.T) {
	var calls []string
	stubRestart(t, func(u string) error { calls = append(calls, u); return nil })
	if err := Apply(filepath.Join(t.TempDir(), "c.yml"), []byte("x"), []Connector{{Unit: "a@1"}}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if want := []string{"a@1"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("restarts = %v", calls)
	}
}
