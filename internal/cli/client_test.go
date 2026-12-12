package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

func TestStreamOutcome(t *testing.T) {
	cases := []struct {
		last    string
		readErr error
		wantErr bool
	}{
		{"ok abc123", nil, false},
		{"ok abc123", errors.New("stream reset"), false}, // confirmation received before disconnect
		{"error: health check never passed", nil, true},
		{"waiting for health check...", errors.New("stream reset"), true},
		{"tunnel restart failed: x; deploy is live", nil, true},
		{"waiting for health check...", nil, true},
		{"ok ", nil, true},
		{"", nil, true},
	}
	for _, c := range cases {
		err := streamOutcome("deploy", c.last, c.readErr)
		if (err != nil) != c.wantErr {
			t.Errorf("streamOutcome(%q, %v) = %v, wantErr=%v", c.last, c.readErr, err, c.wantErr)
		}
	}
}

type progressTransport func(*http.Request) (*http.Response, error)

func (f progressTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A single authenticated POST can be followed only by status reads for that app.
func progressClient(t *testing.T, verb, stream string, reset bool, status func() (int, string)) *Client {
	t.Helper()
	posted := false
	rt := progressTransport(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			defer r.Body.Close()
		}
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Fatal("missing token")
		}
		w := httptest.NewRecorder()
		if !posted && r.Method == http.MethodPost && r.URL.Path == "/api/apps/site/"+verb {
			posted = true
			w.WriteString(stream)
			resp := w.Result()
			if reset {
				resp.Body = io.NopCloser(io.MultiReader(resp.Body, iotest.ErrReader(errors.New("stream reset"))))
			}
			return resp, nil
		}
		if !posted || status == nil || r.Method != http.MethodGet || r.URL.Path != "/api/apps/site/machines" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		code, body := status()
		if code == 0 {
			return nil, errors.New("connection refused")
		}
		w.WriteHeader(code)
		w.WriteString(body)
		return w.Result(), nil
	})
	return &Client{&Transport{BaseURL: "https://oak.test/api", Token: "token", Client: &http.Client{Transport: rt}}}
}

func TestDeployRecoversAfterTunnelReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reads := 0
		c := progressClient(t, "deploy", "waiting...\npending new\n", true, func() (int, string) {
			reads++
			switch reads {
			case 1:
				return 0, ""
			case 2:
				return 502, "tunnel unavailable"
			case 3:
				return 200, `[{"App":"site","ID":"new","State":"starting"}]`
			case 4:
				return 200, `[{"App":"site","ID":"new","State":"running","PID":7},{"App":"site","ID":"old","State":"running","PID":6}]`
			default:
				return 200, `[{"App":"site","ID":"new","State":"running","PID":7}]`
			}
		})
		var out strings.Builder
		if err := c.Deploy(t.Context(), "site", "nginx", "", &out); err != nil {
			t.Fatal(err)
		}
		if reads != 5 || out.String() != "waiting...\npending new\nok new\n" {
			t.Fatalf("reads=%d output=%q", reads, out.String())
		}
	})
}

func TestRestartRequiresMatchingLiveMachineAfterEOF(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{"missing", 200, `[]`},
		{"other ID", 200, `[{"App":"site","ID":"old","State":"running","PID":7}]`},
		{"other app", 200, `[{"App":"other","ID":"new","State":"running","PID":7}]`},
		{"no PID", 200, `[{"App":"site","ID":"new","State":"running","PID":0}]`},
		{"failed", 200, `[{"App":"site","ID":"new","State":"failed","PID":7}]`},
		{"denied", 403, "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			c := progressClient(t, "restart", "pending new\n", false, func() (int, string) {
				reads++
				if reads > 1 {
					t.Fatal("unexpected retry")
				}
				return tc.code, tc.body
			})
			var out strings.Builder
			if err := c.Restart(t.Context(), "site", &out); err == nil || reads != 1 || strings.Contains(out.String(), "ok ") {
				t.Fatalf("err=%v reads=%d output=%q", err, reads, out.String())
			}
		})
	}
}

func TestScaleConfirmationHasDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := progressClient(t, "scale", "pending new\n", false, func() (int, string) {
			return 200, `[{"App":"site","ID":"new","State":"starting"}]`
		})
		start := time.Now()
		err := c.Scale(t.Context(), "site", 256, 1, io.Discard)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 90*time.Second {
			t.Fatalf("elapsed=%s err=%v", time.Since(start), err)
		}
	})
}

func TestDeployOnlyChecksStatusOnFinalPendingMarker(t *testing.T) {
	for _, stream := range []string{
		"pending new\nerror: promotion failed\n",
		"error: health check failed\npending new\n",
		"pending new\nmore progress\n",
		"pending new extra\n",
		"pending \n",
	} {
		c := progressClient(t, "deploy", stream, false, nil)
		if err := c.Deploy(t.Context(), "site", "nginx", "", io.Discard); err == nil {
			t.Errorf("unexpected success from %q", stream)
		}
	}
}
