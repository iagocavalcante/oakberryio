package cfdns

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const testToken = "s3cret-token"

// fakeAPI is a recording Cloudflare stand-in. handler receives every request
// after the bearer token has been checked.
type fakeAPI struct {
	mu   sync.Mutex
	reqs []string
}

func (f *fakeAPI) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reqs...)
}

func newClient(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) (*Client, *fakeAPI) {
	t.Helper()
	api := &fakeAPI{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
			t.Errorf("Authorization = %q; want bearer token", got)
		}
		body, _ := io.ReadAll(r.Body)
		api.mu.Lock()
		api.reqs = append(api.reqs, r.Method+" "+r.URL.RequestURI())
		api.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		handler(w, r, body)
	}))
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL, Token: testToken}, api
}

func ok(w http.ResponseWriter, result string) {
	io.WriteString(w, `{"success":true,"errors":[],"result":`+result+`}`)
}

func TestFindZoneWalksParents(t *testing.T) {
	c, api := newClient(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.URL.Query().Get("name") == "misesnag.app" {
			ok(w, `[{"id":"z1","name":"misesnag.app"}]`)
			return
		}
		ok(w, `[]`)
	})
	z, err := c.FindZone(context.Background(), "www.misesnag.app")
	if err != nil {
		t.Fatalf("FindZone: %v", err)
	}
	if z.ID != "z1" || z.Name != "misesnag.app" {
		t.Fatalf("zone = %+v", z)
	}
	want := []string{"GET /zones?name=www.misesnag.app", "GET /zones?name=misesnag.app"}
	if got := api.log(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("requests = %v; want %v", got, want)
	}
}

func TestFindZoneNoMatchStopsBeforeTLD(t *testing.T) {
	c, api := newClient(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) { ok(w, `[]`) })
	if _, err := c.FindZone(context.Background(), "a.b.example.com"); !errors.Is(err, ErrNoZone) {
		t.Fatalf("err = %v; want ErrNoZone", err)
	}
	want := []string{"GET /zones?name=a.b.example.com", "GET /zones?name=b.example.com", "GET /zones?name=example.com"}
	if got := api.log(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("requests = %v; want %v (never a bare TLD)", got, want)
	}
}

func TestGetRecord(t *testing.T) {
	t.Run("none", func(t *testing.T) {
		c, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) { ok(w, `[]`) })
		rec, err := c.GetRecord(context.Background(), "z1", "x.com")
		if err != nil || rec != nil {
			t.Fatalf("got %v, %v; want nil, nil", rec, err)
		}
	})
	t.Run("skips TXT returns CNAME", func(t *testing.T) {
		c, api := newClient(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			ok(w, `[{"id":"r0","type":"TXT","name":"x.com","content":"v=spf1"},
			        {"id":"r1","type":"CNAME","name":"x.com","content":"t.cfargotunnel.com","proxied":true,"comment":"managed-by: oakberryio"}]`)
		})
		rec, err := c.GetRecord(context.Background(), "z1", "x.com")
		if err != nil || rec == nil {
			t.Fatalf("got %v, %v", rec, err)
		}
		if rec.ID != "r1" || rec.Type != "CNAME" || rec.Content != "t.cfargotunnel.com" || !rec.Proxied || !rec.Managed() {
			t.Fatalf("record = %+v", rec)
		}
		if got := api.log(); len(got) != 1 || got[0] != "GET /zones/z1/dns_records?name=x.com" {
			t.Fatalf("requests = %v", got)
		}
	})
	t.Run("only TXT is no record", func(t *testing.T) {
		c, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			ok(w, `[{"id":"r0","type":"TXT","name":"x.com","content":"hi"}]`)
		})
		if rec, err := c.GetRecord(context.Background(), "z1", "x.com"); err != nil || rec != nil {
			t.Fatalf("got %v, %v; want nil, nil", rec, err)
		}
	})
}

func wantBody(t *testing.T, body []byte) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	want := map[string]any{
		"type": "CNAME", "name": "x.com", "content": "t.cfargotunnel.com",
		"proxied": true, "ttl": float64(1), "comment": ManagedComment,
	}
	if len(got) != len(want) {
		t.Fatalf("body = %v; want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("body[%s] = %v; want %v", k, got[k], v)
		}
	}
}

func TestCreateCNAMESendsManagedProxiedRecord(t *testing.T) {
	c, api := newClient(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		wantBody(t, body)
		ok(w, `{"id":"r9","type":"CNAME","name":"x.com","content":"t.cfargotunnel.com","proxied":true,"comment":"managed-by: oakberryio"}`)
	})
	rec, err := c.CreateCNAME(context.Background(), "z1", "x.com", "t.cfargotunnel.com")
	if err != nil {
		t.Fatalf("CreateCNAME: %v", err)
	}
	if rec.ID != "r9" || !rec.Managed() {
		t.Fatalf("record = %+v", rec)
	}
	if got := api.log(); len(got) != 1 || got[0] != "POST /zones/z1/dns_records" {
		t.Fatalf("requests = %v", got)
	}
}

func TestReplaceRecordUsesPUT(t *testing.T) {
	c, api := newClient(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		wantBody(t, body)
		ok(w, `{"id":"r1","type":"CNAME","name":"x.com","content":"t.cfargotunnel.com","proxied":true,"comment":"managed-by: oakberryio"}`)
	})
	if _, err := c.ReplaceRecord(context.Background(), "z1", "r1", "x.com", "t.cfargotunnel.com"); err != nil {
		t.Fatalf("ReplaceRecord: %v", err)
	}
	if got := api.log(); len(got) != 1 || got[0] != "PUT /zones/z1/dns_records/r1" {
		t.Fatalf("requests = %v", got)
	}
}

func TestDeleteRecordUsesDELETE(t *testing.T) {
	c, api := newClient(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) { ok(w, `{"id":"r1"}`) })
	if err := c.DeleteRecord(context.Background(), "z1", "r1"); err != nil {
		t.Fatalf("DeleteRecord: %v", err)
	}
	if got := api.log(); len(got) != 1 || got[0] != "DELETE /zones/z1/dns_records/r1" {
		t.Fatalf("requests = %v", got)
	}
}

func TestAPIErrorSurfacesMessageButNeverToken(t *testing.T) {
	for name, status := range map[string]int{"200 success:false": 200, "403": 403} {
		t.Run(name, func(t *testing.T) {
			c, _ := newClient(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				w.WriteHeader(status)
				io.WriteString(w, `{"success":false,"errors":[{"code":9109,"message":"Invalid access token"}],"result":null}`)
			})
			_, err := c.FindZone(context.Background(), "x.com")
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), "Invalid access token") {
				t.Fatalf("error %q lacks Cloudflare's message", err)
			}
			if strings.Contains(err.Error(), testToken) {
				t.Fatalf("error leaks the token: %q", err)
			}
		})
	}
}

func TestTransportErrorNeverLeaksToken(t *testing.T) {
	c := &Client{BaseURL: "http://127.0.0.1:1", Token: testToken}
	_, err := c.GetRecord(context.Background(), "z1", "x.com")
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatalf("error leaks the token: %q", err)
	}
}
