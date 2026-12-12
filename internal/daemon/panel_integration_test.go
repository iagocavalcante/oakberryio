package daemon

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/iagocavalcante/oakberryio/internal/cli"
)

// The full Phoenix contract exercises authentication. Here we emulate just
// its identity header and use the actual Go client and Unix transport.
type panelTransport struct {
	http.RoundTripper
	login string
}

func (p panelTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.Header.Set("X-Oak-User", p.login)
	return p.RoundTripper.RoundTrip(r)
}

func panelClient(t *testing.T, socket, login string) *cli.Client {
	t.Helper()
	t.Setenv("OAK_API", "")
	t.Setenv("OAK_SOCKET", socket)
	c, err := cli.NewClient()
	if err != nil {
		t.Fatal(err)
	}
	c.Client.Transport = panelTransport{c.Client.Transport, login}
	c.Client.Timeout = 15 * time.Second
	return c
}

func panelBuildContext(t *testing.T, extra string) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, name := range []string{"Dockerfile", extra} {
		if name == "" {
			continue
		}
		body := "FROM scratch\n"
		if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func runningPanelMachine(t *testing.T, client *cli.Client, app string) cli.Machine {
	t.Helper()
	ms, err := client.Machines(t.Context(), app)
	if err != nil || len(ms) != 1 || ms[0].App != app || ms[0].State != "running" ||
		ms[0].PID <= 0 || ms[0].ID == "" || ms[0].ReleaseID <= 0 {
		t.Fatalf("running machine for %s: %+v, %v", app, ms, err)
	}
	return ms[0]
}

func TestPanelUnixBuildAndDeploy(t *testing.T) {
	socket := startPanelFixture(t)
	alice := panelClient(t, socket, "alice")
	bob := panelClient(t, socket, "bob")
	ctx := t.Context()
	before := runningPanelMachine(t, bob, "theirs")
	var out bytes.Buffer
	build := func(extra string) (string, error) {
		out.Reset()
		return alice.BuildRemote(ctx, "mine", "Dockerfile", nil, panelBuildContext(t, extra), &out)
	}

	image, err := build("")
	if err != nil || !strings.HasPrefix(image, "localhost:5000/mine:") || !strings.Contains(out.String(), "fixture push "+image+"\n") {
		t.Fatalf("remote build: %q, %v, output %q", image, err, out.String())
	}
	// The name is still free. A different owner must not be able to claim
	// it with Alice's registry image even in this pre-deploy window.
	const config = "app='mine'\n[[services]]\ninternal_port=8080"
	if err := bob.Deploy(ctx, "mine", image, config, io.Discard); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("deploy another user's image: %v", err)
	}
	out.Reset()
	if err := alice.Deploy(ctx, "mine", image, config, &out); err != nil {
		t.Fatalf("deploy: %v, output %q", err, out.String())
	}
	mine := runningPanelMachine(t, alice, "mine")
	if !strings.HasSuffix(out.String(), "ok "+mine.ID+"\n") {
		t.Fatalf("deploy did not confirm machine %s: %q", mine.ID, out.String())
	}
	apps, err := alice.AppsDetailed(ctx)
	if err != nil || len(apps) != 1 || apps[0].Name != "mine" || apps[0].Owner != "alice" {
		t.Fatalf("Alice's apps: %+v, %v", apps, err)
	}

	for _, tc := range []struct{ file, output string }{{"FAIL_BUILD", "FAIL_BUILD"}, {".env", "unexpected .env"}} {
		image, err := build(tc.file)
		if err == nil || image != "" || !strings.Contains(out.String(), tc.output) || strings.Contains(out.String(), "fixture push") {
			t.Fatalf("failed build with %s: image %q, err %v, output %q", tc.file, image, err, out.String())
		}
		if got := runningPanelMachine(t, alice, "mine"); got != mine {
			t.Fatalf("failed build changed the running VM: %+v -> %+v", mine, got)
		}
	}
	if err := alice.Restart(ctx, "mine", io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := runningPanelMachine(t, alice, "mine"); got.ID == mine.ID || got.ReleaseID != mine.ReleaseID {
		t.Fatalf("restart after failed builds: %+v -> %+v", mine, got)
	}
	if got := runningPanelMachine(t, bob, "theirs"); got != before {
		t.Fatalf("Bob's VM changed: %+v -> %+v", before, got)
	}
}

func TestPanelUnixConcurrentDeploys(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	started, resume := make(chan struct{}), make(chan struct{})
	socket := servePanelFixture(t, func(app string) {
		if app == "mine" {
			close(started)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
	})
	alice := panelClient(t, socket, "alice")
	bob := panelClient(t, socket, "bob")
	before := runningPanelMachine(t, bob, "theirs")
	result := make(chan error, 1)
	go func() {
		result <- alice.Deploy(ctx, "mine", "nginx:latest", "app='mine'", io.Discard)
	}()
	select {
	case <-started:
	case err := <-result:
		t.Fatalf("deploy finished before reaching VM start: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// The same app is busy, but Bob can deploy and see his new VM while
	// Alice's VM start is still blocked. No polling or timing assumptions.
	if err := alice.Restart(ctx, "mine", io.Discard); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("concurrent restart of mine: %v", err)
	}
	if err := bob.Deploy(ctx, "theirs", "nginx:latest", "app='theirs'", io.Discard); err != nil {
		t.Fatalf("independent deploy: %v", err)
	}
	after := runningPanelMachine(t, bob, "theirs")
	if after.ID == before.ID || after.ReleaseID == before.ReleaseID {
		t.Fatalf("Bob's deploy didn't activate a new release: %+v -> %+v", before, after)
	}
	close(resume)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	runningPanelMachine(t, alice, "mine")
	if got := runningPanelMachine(t, bob, "theirs"); got != after {
		t.Fatalf("Alice's cutover changed Bob's VM: %+v -> %+v", after, got)
	}
}
