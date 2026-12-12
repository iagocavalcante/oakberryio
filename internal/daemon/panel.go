package daemon

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/iagocavalcante/oakberryio/internal/store"
)

// The panel derives one of these headers from an authenticated GitHub
// identity and sends it over the trusted socket. No headers is the legacy
// operator protocol (trusted socket or operator bearer token).
var githubLogin = regexp.MustCompile(`^[A-Za-z0-9]+(-[A-Za-z0-9]+)*$`)

func panelScope(headers http.Header) (store.Scope, bool) {
	var scope store.Scope
	for name, values := range headers {
		admin := strings.EqualFold(name, "X-Oak-Admin")
		if !admin && !strings.EqualFold(name, "X-Oak-User") {
			continue
		}
		if scope.Login != "" || len(values) != 1 || len(values[0]) > 39 || !githubLogin.MatchString(values[0]) {
			return store.Scope{}, false
		}
		scope = store.Scope{Login: values[0], Admin: admin}
	}
	if scope.Login == "" {
		scope.Admin = true
	}
	return scope, true
}

type scopedHandler func(http.ResponseWriter, *http.Request, store.Scope)

func scoped(next scopedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := panelScope(r.Header)
		if !ok {
			http.Error(w, "invalid panel scope", http.StatusBadRequest)
			return
		}
		next(w, r, scope)
	}
}

type operation int

const (
	readApp operation = iota
	writeApp
	buildImage
	deployApp
	manageDomains
)

// Serialize writes per name, including the gap between the ownership
// check and insertion. Reads also enforce ownership in the data query so
// log streams and status checks can proceed while a deployment is running.
func (a *API) appHandler(op operation, next scopedHandler) http.HandlerFunc {
	return scoped(func(w http.ResponseWriter, r *http.Request, scope store.Scope) {
		app, ok := validAppName(w, r)
		if !ok {
			return
		}
		if op == manageDomains && !scope.Admin {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if op != readApp && op != buildImage {
			if _, busy := a.writes.LoadOrStore(app, struct{}{}); busy {
				http.Error(w, "app operation in progress", http.StatusConflict)
				return
			}
			defer a.writes.Delete(app)
		}
		if !scope.Admin {
			exists, allowed, err := a.Store.AppAccess(app, scope)
			if err != nil {
				http.Error(w, "cannot verify owner", http.StatusInternalServerError)
				return
			}
			if !allowed || (!exists && op != buildImage && op != deployApp) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		next(w, r, scope)
	})
}

// handleAccess distinguishes an unused name from an app the actor owns.
// A missing endpoint on an old daemon (404) can never authorize creation.
func (a *API) handleAccess(w http.ResponseWriter, r *http.Request, scope store.Scope) {
	app, ok := validAppName(w, r)
	if !ok {
		return
	}
	exists, allowed, err := a.Store.AppAccess(app, scope)
	switch {
	case err != nil:
		http.Error(w, "cannot verify owner", http.StatusInternalServerError)
	case !allowed:
		http.Error(w, "forbidden", http.StatusForbidden)
	case exists:
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"exists": false})
	}
}

// Keep build references separate even before an app exists and after a
// name is reused. The registry remains private to the host.
func (d *Deployer) imagePrefix(app, user string) string {
	prefix := d.Registry + "/" + app + ":"
	if user != "" {
		prefix += fmt.Sprintf("%x-", sha256.Sum256([]byte(user)))
	}
	return prefix
}

func (d *Deployer) allowedImage(app, user, image string) bool {
	if tag, ok := strings.CutPrefix(image, d.imagePrefix(app, user)); ok {
		return tag != "" && strings.Trim(tag, "0123456789") == ""
	}
	ref, err := name.ParseReference(image)
	if err != nil {
		return false
	}
	switch ref.Context().RegistryStr() {
	case "index.docker.io", "ghcr.io", "quay.io":
		return true
	}
	return false
}
