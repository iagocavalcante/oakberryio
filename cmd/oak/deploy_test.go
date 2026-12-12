package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const panelManifest = `app = "hello"
[build]
dockerfile = "infra/Dockerfile"
[build.args]
MODE = "test"
`

// Run main in a subprocess to check the exit status visible to CI.
// Its environment excludes local Docker, config, proxies and credentials.
func TestPanelDeployBuildsRemotelyByDefault(t *testing.T) {
	if os.Getenv("OAK_TEST_DEPLOY_CHILD") == "1" {
		os.Args = []string{"oak", "deploy"}
		main()
		return
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "infra"), 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "oak.toml"), panelManifest)
	writeFile(t, filepath.Join(dir, "infra", "Dockerfile"), "FROM scratch\nCOPY app.txt /app\n")
	writeFile(t, filepath.Join(dir, "infra", "ignored.txt"), "ignored")
	writeFile(t, filepath.Join(dir, "app.txt"), "application")
	writeFile(t, filepath.Join(dir, ".dockerignore"), ".env\ninfra/\n")
	writeFile(t, filepath.Join(dir, ".env"), "ignored")

	const built = "building\nimage localhost:5000/hello:42\n"
	for _, tc := range []struct {
		name, build, deploy string
		status, exit        int
		message             string
	}{
		{"success", built, "starting\nok m1\n", 200, 0, "ok m1"},
		{"build rejected", "error: build failed\n", "", 200, 1, "build failed"},
		{"build interrupted", "building\n", "", 200, 1, "unexpected final line"},
		{"empty image", "image \n", "", 200, 1, "unexpected final line"},
		{"ambiguous image", "image img:1 img:2\n", "", 200, 1, "unexpected final line"},
		{"deploy rejected", built, "starting\nerror: health check failed\n", 200, 1, "health check failed"},
		{"deploy interrupted", built, "starting\n", 200, 1, "without confirmation"},
		{"expired token", "unauthorized\n", "", 401, 1, "401 Unauthorized"},
		{"concurrent deploy", built, "app busy\n", 409, 1, "409 Conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, r.URL.Path)
				if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer local-test" {
					t.Error("expected authenticated POST")
				}
				switch r.URL.Path {
				case "/api/apps/hello/build":
					if tc.exit == 0 {
						checkBuildRequest(t, r)
					}
					if tc.deploy == "" {
						w.WriteHeader(tc.status)
					}
					fmt.Fprint(w, tc.build)
				case "/api/apps/hello/deploy":
					var payload map[string]string
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Error(err)
					}
					want := map[string]string{"image": "localhost:5000/hello:42", "config": panelManifest}
					if !maps.Equal(payload, want) {
						t.Error("deploy must send only the returned image and the original manifest")
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.deploy)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, executable, "-test.run=^TestPanelDeployBuildsRemotelyByDefault$")
			cmd.Dir = dir
			cmd.Env = []string{
				"HOME=" + t.TempDir(), "PATH=", "OAK_TEST_DEPLOY_CHILD=1",
				"OAK_API=" + srv.URL + "/api/", "OAK_TOKEN=local-test",
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.exit {
				t.Fatalf("want exit %d, got %v, stdout=%q stderr=%q", tc.exit, err, stdout.String(), stderr.String())
			}
			output := stdout.String()
			if tc.exit != 0 {
				output = stderr.String()
			}
			if !strings.Contains(output, tc.message) {
				t.Errorf("output %q missing %q", output, tc.message)
			}
			if strings.Contains(stdout.String()+stderr.String(), "local-test") {
				t.Error("CLI printed the bearer token")
			}
			want := []string{"/api/apps/hello/build"}
			if tc.deploy != "" {
				want = append(want, "/api/apps/hello/deploy")
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(calls, want) {
				t.Errorf("requests = %v, want %v", calls, want)
			}
		})
	}
}

func checkBuildRequest(t *testing.T, r *http.Request) {
	t.Helper()
	if r.Header.Get("Content-Type") != "application/x-tar" || r.Header.Get("X-Oak-Dockerfile") != "infra/Dockerfile" {
		t.Error("incorrect build context or Dockerfile header")
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(r.Header.Get("X-Oak-Build-Args")), &args); err != nil || !maps.Equal(args, map[string]string{"MODE": "test"}) {
		t.Error("incorrect build arguments")
	}
	want := map[string]string{
		"oak.toml":         panelManifest,
		"infra/Dockerfile": "FROM scratch\nCOPY app.txt /app\n",
		"app.txt":          "application",
	}
	tr := tar.NewReader(r.Body)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Error(err)
			return
		}
		data, err := io.ReadAll(tr)
		content, ok := want[hdr.Name]
		if err != nil || !ok || hdr.Typeflag != tar.TypeReg || string(data) != content {
			t.Errorf("unexpected tar entry or content for %q", hdr.Name)
		}
		delete(want, hdr.Name)
	}
	for missing := range want {
		t.Errorf("missing tar entry %q", missing)
	}
}

// A broken ignore file must fail locally before any part of the context is sent.
func TestPanelDeployRejectsInvalidIgnoreFileBeforeUpload(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "oak.toml", "app='hello'")
	writeFile(t, "Dockerfile", "FROM scratch")
	writeFile(t, ".dockerignore", "[\n")
	writeFile(t, ".env", "ignored")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", "")
	t.Setenv("OAK_API", srv.URL+"/api")
	t.Setenv("OAK_TOKEN", "local-test")
	if err := runDeploy(nil); err == nil || !strings.Contains(err.Error(), ".dockerignore") {
		t.Fatalf("expected a local .dockerignore error, got %v", err)
	}
}
