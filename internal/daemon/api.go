package daemon

import (
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/iagocavalcante/oakberryio/internal/appconfig"
	"github.com/iagocavalcante/oakberryio/internal/metrics"
	"github.com/iagocavalcante/oakberryio/internal/secrets"
	"github.com/iagocavalcante/oakberryio/internal/store"
)

//go:embed dashboard.html
var dashboardHTML []byte

//go:embed landing.html
var landingHTML []byte

//go:embed install.sh
var installSH []byte

//go:embed box.sh
var boxSH []byte

// API wires oakd's HTTP surface: deploy, machine listing, logs, secrets,
// volumes and app listing. The same Mux is served on both the trusted unix
// socket and the bearer-token-guarded TCP listener; see daemon.go.
type API struct {
	writes   sync.Map
	Deployer *Deployer
	Store    *store.Store
	Token    string // bearer token required on the TCP listener; unix socket is trusted local access

	// Metrics holds the latest host/VM resource-usage snapshot, published
	// by the daemon's periodic sampling goroutine (see daemon.go's Run and
	// sampleMetrics) and read by handleMetrics.
	Metrics *metricsHolder
}

// Mux builds the http.ServeMux shared by both listeners.
func (a *API) Mux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /apps/{name}/deploy", a.appHandler(a.handleDeploy))
	mux.HandleFunc("POST /apps/{name}/build", a.appHandler(a.handleBuild))
	mux.HandleFunc("POST /apps/{name}/restart", a.appHandler(a.handleRestart))
	mux.HandleFunc("POST /apps/{name}/scale", a.appHandler(a.handleScale))
	mux.HandleFunc("DELETE /apps/{name}", a.appHandler(a.handleDestroy))
	mux.HandleFunc("GET /apps/{name}/machines", a.appHandler(a.handleMachines))
	mux.HandleFunc("GET /apps/{name}/logs", a.appHandler(a.handleLogs))
	mux.HandleFunc("PUT /apps/{name}/secrets", a.appHandler(a.handleSecrets))
	mux.HandleFunc("GET /apps/{name}/secrets", a.appHandler(a.handleListSecrets))
	mux.HandleFunc("DELETE /apps/{name}/secrets", a.appHandler(a.handleUnsetSecrets))
	mux.HandleFunc("POST /apps/{name}/volumes", a.appHandler(a.handleCreateVolume))
	mux.HandleFunc("POST /apps/{name}/ssh", a.appHandler(a.handleSSH))
	mux.HandleFunc("GET /apps/{name}/domains", a.appHandler(a.handleListDomains))
	mux.HandleFunc("POST /apps/{name}/domains", a.appHandler(a.handleAddDomain))
	mux.HandleFunc("DELETE /apps/{name}/domains/{hostname}", a.appHandler(a.handleRemoveDomain))
	mux.HandleFunc("POST /apps/{name}/domains/{hostname}/dns", a.appHandler(a.handlePointDNS))
	mux.HandleFunc("GET /apps", a.handleApps)
	mux.HandleFunc("GET /metrics", a.handleMetrics)
	mux.HandleFunc("GET /dashboard", a.handleDashboard)
	mux.HandleFunc("GET /{$}", a.handleLanding)
	mux.HandleFunc("GET /install.sh", a.handleInstallScript)
	mux.HandleFunc("GET /box.sh", a.handleBoxScript)
	return mux
}

// handleBoxScript serves the box bootstrap at oakberryio.<domain>/box.sh so
// `curl -fsSL oakberryio.<domain>/box.sh | sudo OAK_DOMAIN=... bash` turns a
// fresh Ubuntu Server into an oak box. Public (carries no data), exempt from
// AuthMiddleware; it pulls the versioned release from GitHub.
func (a *API) handleBoxScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	_, _ = w.Write(boxSH)
}

// handleInstallScript serves the CLI installer at oakberryio.<domain>/install.sh
// so `curl -fsSL oakberryio.<domain>/install.sh | sh` works. Public (carries no
// data), so it's exempt from AuthMiddleware. The script itself pulls the oak
// binary from GitHub releases.
func (a *API) handleInstallScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	_, _ = w.Write(installSH)
}

// handleLanding serves the public project landing page at the root of the
// tunneled host (oakberryio.<domain>/). Like /dashboard it carries no data
// and is exempt from AuthMiddleware. "GET /{$}" matches only the exact root
// path, so it never shadows the API routes above.
func (a *API) handleLanding(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(landingHTML)
}

// AuthMiddleware wraps next with a bearer-token check against a.Token. It's
// applied only to the TCP listener; the unix socket is served bare.
//
// GET /dashboard is exempt: it's a plain browser navigation (typing/
// clicking a URL), which can't attach an Authorization header, and the page
// itself carries no data -- only inline JS that calls GET /metrics with a
// bearer token it holds in localStorage. That real data endpoint stays
// behind this same check.
func (a *API) AuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && (r.URL.Path == "/dashboard" || r.URL.Path == "/" || r.URL.Path == "/install.sh" || r.URL.Path == "/box.sh") {
			next.ServeHTTP(w, r)
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(token), []byte(a.Token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleDeploy runs a deploy and streams progress lines to the client.
// Headers can't change once streaming starts, so the response is always
// 200 OK; the caller must parse the stream for the outcome line ("ok
// <machine-id>", or "error: <message>" as the last line). "ok" is emitted
// as soon as the new machine is healthy and cut over, before the tunnel
// restart that follows, so it is not necessarily the last line and the
// stream may even be reset right after it.
//
// The plan's documented body is {"image": "..."}; that alone can't
// bootstrap a brand new app's first deploy (there's no oak.toml on file
// yet), so this also accepts an optional "config" field carrying the
// oak.toml text. A redeploy of an already-known app can omit it and reuse
// the last stored config -- see resolveConfig.
//
// An optional "owner" field records who created the app (e.g. a GitHub
// login, set by the frontend panel; the CLI leaves it empty). It's
// create-time only -- see Store.UpsertAppWithOwner -- so a redeploy can pass a
// different (or no) owner without changing what was recorded on first
// deploy.
func (a *API) handleDeploy(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !appconfig.ValidName(name) {
		http.Error(w, fmt.Sprintf("invalid app name %q", name), http.StatusBadRequest)
		return
	}
	var body struct {
		Image  string `json:"image"`
		Config string `json:"config"`
		Owner  string `json:"owner"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, fmt.Sprintf("decode body: %v", err), http.StatusBadRequest)
		return
	}
	if body.Image == "" {
		http.Error(w, "image is required", http.StatusBadRequest)
		return
	}

	cfg, err := a.resolveConfig(name, body.Config)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if user := r.Header.Get("X-Oak-User"); user != "" {
		body.Owner = user
		if len(cfg.Domains) > 0 || !a.Deployer.allowedImage(name, user, body.Image) {
			http.Error(w, "forbidden domain or image", http.StatusForbidden)
			return
		}
		// Use the same collision checks as panel-managed custom domains.
		err := a.Deployer.checkHostnameFree(name, a.Deployer.defaultHostname(name), nil)
		if errors.Is(err, ErrHostnameReserved) || errors.Is(err, ErrHostnameTaken) {
			http.Error(w, "reserved hostname", http.StatusForbidden)
			return
		}
		if err != nil {
			http.Error(w, "cannot verify routes", http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	progress := func(msg string) {
		fmt.Fprint(w, msg)
		if flusher != nil {
			flusher.Flush()
		}
	}

	// Success is signalled by bootFromRelease itself ("ok <machine-id>",
	// emitted before the tunnel restart that may sever this stream), so the
	// handlers below only ever add an error or a warning after it.
	_, err = a.Deployer.deploy(r.Context(), cfg, body.Image, body.Owner, progress)
	if err != nil {
		progress(fmt.Sprintf("error: %v\n", err))
		return
	}
}

// resolveConfig parses tomlText as this app's oak.toml when given, else
// falls back to the app's last stored config.
func (a *API) resolveConfig(name, tomlText string) (*appconfig.Config, error) {
	if tomlText != "" {
		cfg, err := appconfig.Parse([]byte(tomlText))
		if err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
		if cfg.App != name {
			return nil, fmt.Errorf("config app %q does not match URL app %q", cfg.App, name)
		}
		return cfg, nil
	}

	raw, err := a.Store.AppConfig(name)
	if err != nil {
		return nil, fmt.Errorf("app %q has no stored config; first deploy must include \"config\": %w", name, err)
	}
	var cfg appconfig.Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, fmt.Errorf("decode stored config for %q: %w", name, err)
	}
	return &cfg, nil
}

// handleBuild builds and pushes app's image on the box -- the `oak deploy
// --remote` path, see docs/plans/2026-09-15-remote-build-design.md. The
// request body is a tar of the build context; the dockerfile path and
// build args travel as the X-Oak-Dockerfile and X-Oak-Build-Args headers
// (the latter a JSON object, possibly absent/empty for no build args).
//
// Everything that can still fail as a normal HTTP error -- a bad app name,
// unparsable headers, a malformed or path-escaping tar -- is checked before
// any output is written. Once the docker build starts, the contract matches
// handleDeploy: the response is always 200 OK and the real outcome is the
// final streamed line, "image <ref>" on success or "error: <message>" on
// failure.
func (a *API) handleBuild(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !appconfig.ValidName(name) {
		http.Error(w, fmt.Sprintf("invalid app name %q", name), http.StatusBadRequest)
		return
	}

	dockerfile := r.Header.Get("X-Oak-Dockerfile")
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	buildArgs, err := parseBuildArgsHeader(r.Header.Get("X-Oak-Build-Args"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	buildRoot := filepath.Join(a.Deployer.DataDir, "build-tmp")
	if err := os.MkdirAll(buildRoot, 0755); err != nil {
		http.Error(w, fmt.Sprintf("mkdir build root: %v", err), http.StatusInternalServerError)
		return
	}
	ctxDir, err := os.MkdirTemp(buildRoot, "")
	if err != nil {
		http.Error(w, fmt.Sprintf("create build context dir: %v", err), http.StatusInternalServerError)
		return
	}
	defer os.RemoveAll(ctxDir)

	if err := extractBuildContext(r.Body, ctxDir); err != nil {
		http.Error(w, fmt.Sprintf("extract build context: %v", err), http.StatusBadRequest)
		return
	}
	// dockerfile is as untrusted as any other tar entry name -- it travels
	// in a header instead of the tar, but a "-f ../../etc/passwd"-shaped
	// value would otherwise hand docker a path outside ctxDir, so it goes
	// through the exact same escape guard as every extracted file.
	dockerfilePath, err := safeExtractPath(ctxDir, dockerfile)
	if err != nil {
		http.Error(w, fmt.Sprintf("dockerfile: %v", err), http.StatusBadRequest)
		return
	}

	root, err := os.OpenRoot(ctxDir)
	if err != nil {
		http.Error(w, "cannot open build context", 500)
		return
	}
	info, err := root.Stat(filepath.Clean(dockerfile))
	root.Close()
	if err != nil || !info.Mode().IsRegular() {
		http.Error(w, "invalid Dockerfile in build context", 400)
		return
	}

	image := fmt.Sprintf("%s%d", a.Deployer.imagePrefix(name, r.Header.Get("X-Oak-User")), time.Now().UnixNano())
	dockerArgs := buildDockerBuildArgs(image, dockerfilePath, ctxDir, buildArgs)

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	fw := flushWriter{w: w, flusher: flusher}

	buildCmd := exec.CommandContext(r.Context(), "docker", dockerArgs...)
	buildCmd.Stdout = fw
	buildCmd.Stderr = fw
	if err := buildCmd.Run(); err != nil {
		fmt.Fprintf(fw, "error: docker build: %v\n", err)
		return
	}

	pushCmd := exec.CommandContext(r.Context(), "docker", "push", image)
	pushCmd.Stdout = fw
	pushCmd.Stderr = fw
	if err := pushCmd.Run(); err != nil {
		fmt.Fprintf(fw, "error: docker push: %v\n", err)
		return
	}

	fmt.Fprintf(fw, "image %s\n", image)
}

// handleRestart reboots app from its latest stored release, with no
// rebuild. Streams progress exactly like handleDeploy; see that handler's
// doc comment for the wire contract (always 200, final line is "ok
// <machine-id>" or "error: <message>").
func (a *API) handleRestart(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !appconfig.ValidName(name) {
		http.Error(w, fmt.Sprintf("invalid app name %q", name), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	progress := func(msg string) {
		fmt.Fprint(w, msg)
		if flusher != nil {
			flusher.Flush()
		}
	}

	_, err := a.Deployer.Restart(r.Context(), name, progress)
	if err != nil {
		progress(fmt.Sprintf("error: %v\n", err))
		return
	}
}

// handleScale resizes app's VM (memory and/or CPU count) and reboots it
// from its latest release, streaming progress the same way handleDeploy and
// handleRestart do. Rejects a request that leaves both fields zero -- that
// would be a no-op resize that still reboots the app for nothing.
func (a *API) handleScale(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !appconfig.ValidName(name) {
		http.Error(w, fmt.Sprintf("invalid app name %q", name), http.StatusBadRequest)
		return
	}
	var body struct {
		MemoryMB int `json:"memory_mb"`
		CPUs     int `json:"cpus"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, fmt.Sprintf("decode body: %v", err), http.StatusBadRequest)
		return
	}
	if body.MemoryMB == 0 && body.CPUs == 0 {
		http.Error(w, "at least one of memory_mb or cpus is required", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	progress := func(msg string) {
		fmt.Fprint(w, msg)
		if flusher != nil {
			flusher.Flush()
		}
	}

	_, err := a.Deployer.Scale(r.Context(), name, body.MemoryMB, body.CPUs, progress)
	if err != nil {
		progress(fmt.Sprintf("error: %v\n", err))
		return
	}
}

// handleDestroy tears down app entirely: every machine, all its rows, its
// on-disk artifacts, and its tunnel route.
func (a *API) handleDestroy(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !appconfig.ValidName(name) {
		http.Error(w, fmt.Sprintf("invalid app name %q", name), http.StatusBadRequest)
		return
	}
	if err := a.Deployer.Destroy(r.Context(), name); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) handleMachines(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !appconfig.ValidName(name) {
		http.Error(w, fmt.Sprintf("invalid app name %q", name), http.StatusBadRequest)
		return
	}
	machines, err := a.Store.MachinesForApp(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(machines)
}

// handleLogs dumps the most recently created machine's log file. With
// ?follow=1 it tails the file until the client disconnects.
func (a *API) handleLogs(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !appconfig.ValidName(name) {
		http.Error(w, fmt.Sprintf("invalid app name %q", name), http.StatusBadRequest)
		return
	}
	machines, err := a.Store.MachinesForApp(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(machines) == 0 {
		http.Error(w, "no machines for app "+name, http.StatusNotFound)
		return
	}
	// MachinesForApp orders by created_at descending; the most recent is first.
	m := machines[0]
	logPath := filepath.Join(a.Deployer.LogDir, name, m.ID+".log")

	f, err := os.Open(logPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	flusher, _ := w.(http.Flusher)

	if r.URL.Query().Get("follow") != "1" {
		_, _ = io.Copy(w, f)
		return
	}

	buf := make([]byte, 4096)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			w.Write(buf[:n])
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err == io.EOF {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		if err != nil {
			return
		}
	}
}

func (a *API) handleSecrets(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !appconfig.ValidName(name) {
		http.Error(w, fmt.Sprintf("invalid app name %q", name), http.StatusBadRequest)
		return
	}
	var body map[string]string
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if a.Deployer.Identity == nil {
		http.Error(w, "no age identity loaded; cannot encrypt secrets", http.StatusInternalServerError)
		return
	}

	recipient := a.Deployer.Identity.Recipient().String()
	for key, value := range body {
		ct, err := secrets.Encrypt(recipient, []byte(value))
		if err != nil {
			http.Error(w, fmt.Sprintf("encrypt %s: %v", key, err), http.StatusInternalServerError)
			return
		}
		if err := a.Store.PutSecret(name, key, ct); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleListSecrets returns the sorted key names of app's secrets, never
// their ciphertext or plaintext values.
func (a *API) handleListSecrets(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !appconfig.ValidName(name) {
		http.Error(w, fmt.Sprintf("invalid app name %q", name), http.StatusBadRequest)
		return
	}
	encrypted, err := a.Store.Secrets(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	keys := make([]string, 0, len(encrypted))
	for k := range encrypted {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(keys)
}

// handleUnsetSecrets deletes the named secret keys for app. Missing keys are
// silently ignored, matching DeleteSecret's own semantics.
func (a *API) handleUnsetSecrets(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !appconfig.ValidName(name) {
		http.Error(w, fmt.Sprintf("invalid app name %q", name), http.StatusBadRequest)
		return
	}
	var body struct {
		Keys []string `json:"keys"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for _, key := range body.Keys {
		if err := a.Store.DeleteSecret(name, key); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) handleCreateVolume(w http.ResponseWriter, r *http.Request) {
	app := r.PathValue("name")
	if !appconfig.ValidName(app) {
		http.Error(w, fmt.Sprintf("invalid app name %q", app), http.StatusBadRequest)
		return
	}
	var body struct {
		Name   string `json:"name"`
		SizeGB int    `json:"size_gb"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if body.Name == "" || body.SizeGB <= 0 {
		http.Error(w, "name and a positive size_gb are required", http.StatusBadRequest)
		return
	}
	// body.Name becomes part of a filesystem path below (dir/<app>/<name>.img);
	// reject anything that isn't a plain app-style name before it gets there.
	if !appconfig.ValidName(body.Name) {
		http.Error(w, fmt.Sprintf("invalid volume name %q", body.Name), http.StatusBadRequest)
		return
	}

	dir := filepath.Join(a.Deployer.DataDir, "volumes", app)
	if err := os.MkdirAll(dir, 0755); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	path := filepath.Join(dir, body.Name+".img")

	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	saved := false
	defer func() {
		if !saved {
			os.Remove(path)
		}
	}()
	closeErr := f.Close()
	if closeErr != nil {
		http.Error(w, closeErr.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.Truncate(path, int64(body.SizeGB)<<30); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := formatVolume(path); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := a.Store.CreateVolume(app, body.Name, path, body.SizeGB); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	saved = true
	w.WriteHeader(http.StatusCreated)
}

// handleSSH bridges a raw duplex connection from the CLI to app's running
// machine over its Firecracker vsock device, for `oak ssh`. Unlike every
// other handler here, the response is a hijacked raw connection, not a
// normal HTTP response: see docs/plans/2026-09-14-ssh-and-stateful-design.md
// and internal/cli's Ssh client method for the wire contract on the other
// end.
//
// The vsock dial and CONNECT handshake happen before the hijack so a
// failure up to that point can still be reported as a normal HTTP error;
// once hijacked and the "200 OK" status line is on the wire, any further
// failure can only be reported as a line of text on the stream itself.
func (a *API) handleSSH(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !appconfig.ValidName(name) {
		http.Error(w, fmt.Sprintf("invalid app name %q", name), http.StatusBadRequest)
		return
	}

	machines, err := a.Store.MachinesForApp(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var running *store.Machine
	for i := range machines {
		if machines[i].State == "running" {
			running = &machines[i]
			break
		}
	}
	if running == nil {
		http.Error(w, "no running machine for app "+name, http.StatusNotFound)
		return
	}

	vsockConn, err := dialVsock(vsockSocketPath(a.Deployer.socketDir(), running.ID), sshAgentPort)
	if err != nil {
		http.Error(w, fmt.Sprintf("connect to guest agent: %v", err), http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		vsockConn.Close()
		http.Error(w, "connection does not support hijacking", http.StatusInternalServerError)
		return
	}
	clientConn, _, err := hijacker.Hijack()
	if err != nil {
		vsockConn.Close()
		http.Error(w, fmt.Sprintf("hijack: %v", err), http.StatusInternalServerError)
		return
	}

	if _, err := clientConn.Write([]byte("HTTP/1.1 200 OK\r\n\r\n")); err != nil {
		vsockConn.Close()
		clientConn.Close()
		return
	}

	bridge(clientConn, vsockConn)
}

// handleApps lists registered apps. Plain GET /apps returns the []string
// the CLI has always expected; GET /apps?detail=1 additionally includes
// each app's owner (see Store.AppsDetailed), for the frontend panel to
// filter/enforce by.
func (a *API) handleApps(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("detail") == "1" {
		apps, err := a.Store.AppsDetailed()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out := make([]appDetail, 0, len(apps))
		for _, app := range apps {
			detail := appDetail{AppInfo: app}
			if a.Deployer.Domain != "" {
				detail.URL = "https://" + a.Deployer.defaultHostname(app.Name)
			}
			// One app's unreadable config must not break the whole list (it
			// never could before domain_count existed): report 0 and log it.
			if detail.DomainCount, err = a.Deployer.customDomainCount(app.Name); err != nil {
				log.Printf("oakd: domain count for %s: %v", app.Name, err)
				detail.DomainCount = 0
			}
			out = append(out, detail)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
		return
	}

	apps, err := a.Store.Apps()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sort.Strings(apps)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(apps)
}

// metricsMachine is one running microVM's identity (from the store) joined
// with its latest sampled resource usage, as returned by GET /metrics.
type metricsMachine struct {
	ID       string  `json:"id"`
	App      string  `json:"app"`
	IP       string  `json:"ip"`
	PID      int64   `json:"pid"`
	State    string  `json:"state"`
	CPUPct   float64 `json:"cpu_pct"`
	MemBytes uint64  `json:"mem_bytes"`
}

// handleMetrics returns the latest host/VM resource-usage snapshot (see
// docs/plans/2026-09-15-control-panel-design.md), joining the store's
// current running machines with the daemon's background sampler output.
// A machine the sampler hasn't published metrics for yet (e.g. it started
// after the last sample tick) simply reports zero.
func (a *API) handleMetrics(w http.ResponseWriter, r *http.Request) {
	machines, err := a.Store.RunningMachines()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	snap := a.Metrics.get()

	out := struct {
		Host     metrics.HostMetrics `json:"host"`
		Machines []metricsMachine    `json:"machines"`
	}{
		Host:     snap.Host,
		Machines: make([]metricsMachine, 0, len(machines)),
	}
	for _, m := range machines {
		mm := snap.Machines[m.ID]
		out.Machines = append(out.Machines, metricsMachine{
			ID:       m.ID,
			App:      m.App,
			IP:       m.IP,
			PID:      m.PID,
			State:    m.State,
			CPUPct:   mm.CPUPct,
			MemBytes: mm.MemBytes,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// handleDashboard serves the control panel's single embedded HTML page. It
// is deliberately exempt from AuthMiddleware -- see that function's doc
// comment.
func (a *API) handleDashboard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(dashboardHTML)
}

// appDetail is one entry of GET /apps?detail=1: the store's name/owner plus
// the app's default URL ("" when the box has no domain) and how many custom
// domains it serves (oak.toml plus panel). A separate type keeps store.AppInfo
// free of daemon concerns; the plain /apps list is unchanged for the CLI.
type appDetail struct {
	store.AppInfo
	URL         string `json:"url"`
	DomainCount int    `json:"domain_count"`
}

// domainErrorStatus maps the domain operations' sentinel errors to the HTTP
// status the API contract documents; anything else is a 500.
func domainErrorStatus(err error) int {
	switch {
	case errors.Is(err, ErrInvalidHostname):
		return http.StatusBadRequest
	case errors.Is(err, ErrAppNotFound), errors.Is(err, ErrDomainNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrHostnameReserved), errors.Is(err, ErrHostnameTaken),
		errors.Is(err, ErrNotPanelDomain), errors.Is(err, ErrRecordElsewhere):
		return http.StatusConflict
	case errors.Is(err, ErrDNSDisabled):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// validAppName reads {name} from the URL and writes a 400 if it is not a
// valid app name, returning ok=false so the handler stops.
func validAppName(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := r.PathValue("name")
	if !appconfig.ValidName(name) {
		http.Error(w, fmt.Sprintf("invalid app name %q", name), http.StatusBadRequest)
		return "", false
	}
	return name, true
}

// writeDomain replies with info as JSON at status, or the error mapped by
// domainErrorStatus as plain text like the rest of the API.
func writeDomain(w http.ResponseWriter, status int, info DomainInfo, err error) {
	if err != nil {
		http.Error(w, err.Error(), domainErrorStatus(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(info)
}

func (a *API) handleListDomains(w http.ResponseWriter, r *http.Request) {
	name, ok := validAppName(w, r)
	if !ok {
		return
	}
	domains, err := a.Deployer.ListDomains(r.Context(), name)
	if err != nil {
		http.Error(w, err.Error(), domainErrorStatus(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(domains)
}

func (a *API) handleAddDomain(w http.ResponseWriter, r *http.Request) {
	name, ok := validAppName(w, r)
	if !ok {
		return
	}
	var body struct {
		Hostname string `json:"hostname"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, fmt.Sprintf("decode body: %v", err), http.StatusBadRequest)
		return
	}
	info, err := a.Deployer.AddDomain(r.Context(), name, body.Hostname)
	writeDomain(w, http.StatusCreated, info, err)
}

func (a *API) handleRemoveDomain(w http.ResponseWriter, r *http.Request) {
	name, ok := validAppName(w, r)
	if !ok {
		return
	}
	info, err := a.Deployer.RemoveDomain(r.Context(), name, r.PathValue("hostname"))
	writeDomain(w, http.StatusOK, info, err)
}

func (a *API) handlePointDNS(w http.ResponseWriter, r *http.Request) {
	name, ok := validAppName(w, r)
	if !ok {
		return
	}
	var body struct {
		Replace bool `json:"replace"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, fmt.Sprintf("decode body: %v", err), http.StatusBadRequest)
		return
	}
	info, err := a.Deployer.PointDNS(r.Context(), name, r.PathValue("hostname"), body.Replace)
	writeDomain(w, http.StatusOK, info, err)
}
