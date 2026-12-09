package tunnel

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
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
	if err := Apply(path, data, []string{"a@1", "a@2"}); err != nil {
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
	err := Apply(path, []byte("tunnel: t\n"), []string{"a@1", "a@2"})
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
