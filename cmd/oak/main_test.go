package main

import (
	"archive/tar"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
)

// TestParseFlagsAnywhere covers the property the bare flag package lacks:
// flags are honored whether they come before or after the positional args.
func TestParseFlagsAnywhere(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantPos  []string
		wantBool bool
		wantStr  string
	}{
		{"flag after positional", []string{"app", "-y"}, []string{"app"}, true, ""},
		{"flag before positional", []string{"-y", "app"}, []string{"app"}, true, ""},
		{"no flag", []string{"app"}, []string{"app"}, false, ""},
		{"value flag after positional", []string{"app", "-s", "1gb"}, []string{"app"}, false, "1gb"},
		{"value flag before positional", []string{"-s", "1gb", "app"}, []string{"app"}, false, "1gb"},
		{"interspersed", []string{"-y", "app", "-s", "512mb"}, []string{"app"}, true, "512mb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("t", flag.ContinueOnError)
			b := fs.Bool("y", false, "")
			s := fs.String("s", "", "")
			pos, err := parseFlagsAnywhere(fs, tc.args)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if !reflect.DeepEqual(pos, tc.wantPos) {
				t.Errorf("positional = %v, want %v", pos, tc.wantPos)
			}
			if *b != tc.wantBool {
				t.Errorf("-y = %v, want %v", *b, tc.wantBool)
			}
			if *s != tc.wantStr {
				t.Errorf("-s = %q, want %q", *s, tc.wantStr)
			}
		})
	}
}

func TestPanelDeployBuildsRemotelyByDefault(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("oak.toml", []byte("app='hello'"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("Dockerfile", []byte("FROM scratch"), 0600); err != nil {
		t.Fatal(err)
	}
	calls := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer personal" || r.Method != "POST" {
			t.Error("missing authenticated POST")
		}
		calls <- r.URL.Path
		switch r.URL.Path {
		case "/api/apps/hello/build":
			if _, err := tar.NewReader(r.Body).Next(); err != nil {
				t.Error(err)
			}
			fmt.Fprintln(w, "image localhost:5000/hello:42")
		case "/api/apps/hello/deploy":
			fmt.Fprintln(w, "ok m1")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("OAK_API", srv.URL+"/api/")
	t.Setenv("OAK_TOKEN", "personal")
	t.Setenv("PATH", "")
	if err := runDeploy(nil); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || <-calls != "/api/apps/hello/build" || <-calls != "/api/apps/hello/deploy" {
		t.Fatal("expected build then deploy")
	}
}
