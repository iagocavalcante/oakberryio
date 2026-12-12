package daemon

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/iagocavalcante/oakberryio/internal/store"
)

// X-Oak-User is supplied by the panel over the trusted socket. Direct
// operator requests retain their privileged access. Serialize writes per
// name, including the gap between the first ownership check and insertion.
func (a *API) appHandler(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		app := r.PathValue("name")
		build := r.Pattern == "POST /apps/{name}/build"
		deploy := r.Pattern == "POST /apps/{name}/deploy"
		if r.Method != "GET" && r.Method != "HEAD" && !build {
			if _, busy := a.writes.LoadOrStore(app, struct{}{}); busy {
				http.Error(w, "app operation in progress", http.StatusConflict)
				return
			}
			defer a.writes.Delete(app)
		}
		if user := r.Header.Get("X-Oak-User"); user != "" {
			owner, err := a.Store.AppOwner(app)
			switch {
			case errors.Is(err, store.ErrAppNotFound) && (build || deploy):
			case err != nil && !errors.Is(err, store.ErrAppNotFound):
				http.Error(w, "cannot verify owner", http.StatusInternalServerError)
				return
			case owner != user:
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		next(w, r)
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
