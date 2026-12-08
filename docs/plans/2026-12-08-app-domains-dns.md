# App domains and DNS Implementation Plan

> **For Claude:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task.

**Goal:** Let a panel admin see every URL an app serves, add and remove
domains, and have oakd create the Cloudflare DNS record, per
`docs/plans/2026-12-08-app-domains-dns-design.md` (read it first).

**Architecture:** oakd stores panel-added domains in a new `app_domains`
table, routes them through the tunnel alongside `oak.toml` domains, and
manages Cloudflare DNS through a new standard-library client
(`internal/cfdns`). Four new API endpoints expose it; oak-panel calls them
over the existing unix-socket client and renders a Domains card.

**Tech Stack:** Go 1.25 (stdlib `net/http`, `database/sql` + modernc
sqlite), Phoenix LiveView 1.x (oak-panel), Cloudflare API v4.

**Repos and branches:**
- `~/Workspaces/IagoCavalcante/oakberryio`, branch `feat/app-domains-dns`
  (Tasks 1–6). Test: `go test ./...`. Vet: `go vet ./...`.
- `~/Workspaces/IagoCavalcante/oak-panel`, branch `feat/app-domains`
  (Tasks 7–9). Test: `mix test`. Format: `mix format`. Both suites are green
  on the starting commit.

**Rules for every task:** TDD (failing test first, watch it fail, then
implement). Match the surrounding code's style: doc comments on every
exported identifier explaining *why*, wrapped errors with context
(`fmt.Errorf("…: %w", err)`). No new dependencies in either repo. Commit
after each task with a `feat:`/`test:`/`docs:` message.

---

## The API contract (Tasks 4 and 7 both build to this)

```
GET    /apps/{name}/domains                     200 [DomainInfo]
POST   /apps/{name}/domains        {"hostname"} 201 DomainInfo
DELETE /apps/{name}/domains/{hostname}          200 DomainInfo (dns.detail says what happened to the record)
POST   /apps/{name}/domains/{hostname}/dns {"replace": bool}   200 DomainInfo
GET    /apps?detail=1   each entry gains "url" (default URL) and "domain_count" (custom domains: oak.toml + panel)
```

```json
DomainInfo = {"hostname": "misesnag.app", "url": "https://misesnag.app",
  "source": "default" | "oak.toml" | "panel",
  "dns": {"status": "ok|wildcard|missing|elsewhere|no_zone|unknown",
          "target": "string, current record content when one exists",
          "managed": bool, "detail": "human-readable, may be empty"}}
```

Error statuses (plain-text body, like the rest of the API):
- 400 invalid app name, invalid hostname, bad JSON
- 404 app not found; hostname not one of this app's hostnames
- 409 hostname reserved; hostname served by another app; DELETE on a
  `default`/`oak.toml` hostname; `/dns` with `replace:false` when the record
  points elsewhere; `/dns` on the default hostname
- 503 `/dns` when DNS management is off (no token) or the tunnel isn't
  configured

---

### Task 1: `app_domains` storage

**Files:**
- Modify: `internal/store/schema.sql`, `internal/store/store.go`
- Test: `internal/store/store_test.go`

**Step 1: failing tests** (use the existing `openTemp(t)` helper):
- `TestAppDomainsAddListRemove`: upsert apps `a` and `b`; add `x.com` to
  `a`; `AppDomains("a")` == `["x.com"]`; `AppDomains("b")` is empty;
  `RemoveAppDomain("a","x.com")` returns `true`; a second remove returns
  `false`; list is empty.
- `TestAddAppDomainRejectsHostnameOfAnotherApp`: add `x.com` to `a`, adding
  it to `b` returns an error matching `errors.Is(err, store.ErrDomainTaken)`.
  Adding it to `a` again is also `ErrDomainTaken` (callers check ownership
  first and give a better message).
- `TestAllAppDomains`: returns `map[hostname]app` across apps.
- `TestDeleteDomainsForApp`: removes only that app's rows.
- `TestAddAppDomainRequiresApp`: adding to an app that doesn't exist fails
  (foreign key; `PRAGMA foreign_keys=ON` is already set in `Open`).

**Step 2:** `go test ./internal/store/` → FAIL (undefined).

**Step 3: implement.** Append to `schema.sql`:

```sql
CREATE TABLE IF NOT EXISTS app_domains (
  hostname TEXT PRIMARY KEY, app TEXT NOT NULL REFERENCES apps(name),
  created_at TEXT NOT NULL DEFAULT (datetime('now')));
```

`CREATE TABLE IF NOT EXISTS` makes this safe on existing databases; no
migration function is needed (unlike `addAppsOwnerColumn`, which adds a
column). In `store.go`:

```go
// ErrDomainTaken is returned by AddAppDomain when the hostname is already
// recorded for any app (hostname is the table's primary key).
var ErrDomainTaken = errors.New("domain already taken")

func (s *Store) AddAppDomain(app, hostname string) error            // INSERT; map sqlite UNIQUE/PK violation to ErrDomainTaken
func (s *Store) RemoveAppDomain(app, hostname string) (bool, error)  // DELETE … WHERE app=? AND hostname=?; RowsAffected>0
func (s *Store) AppDomains(app string) ([]string, error)             // ORDER BY hostname
func (s *Store) AllAppDomains() (map[string]string, error)           // hostname -> app
func (s *Store) DeleteDomainsForApp(app string) error
```

Detect the constraint violation by checking the error string for
`UNIQUE constraint failed` (modernc sqlite has no exported code constant in
this codebase; look for an existing pattern in `store.go` first and reuse it
if there is one).

**Step 4:** `go test ./internal/store/` → PASS.

**Step 5:** commit `feat(store): app_domains table for panel-added domains`.

---

### Task 2: `internal/cfdns` Cloudflare DNS client

**Files:**
- Create: `internal/cfdns/cfdns.go`, `internal/cfdns/cfdns_test.go`

**API used** (all `Authorization: Bearer <token>`, JSON envelope
`{"success": bool, "errors": [{"code": int, "message": string}], "result": …}`):
- `GET  {base}/zones?name={name}` → `result: [{"id","name"}]`
- `GET  {base}/zones/{zone}/dns_records?name={host}` → `result: [Record]`
- `POST {base}/zones/{zone}/dns_records` body `{"type":"CNAME","name":host,"content":target,"proxied":true,"ttl":1,"comment":ManagedComment}`
- `PUT  {base}/zones/{zone}/dns_records/{id}` same body (full overwrite, type included)
- `DELETE {base}/zones/{zone}/dns_records/{id}`

Default base: `https://api.cloudflare.com/client/v4`.

**Interface:**

```go
const ManagedComment = "managed-by: oakberryio"

var ErrNoZone = errors.New("cfdns: no zone in this account covers the hostname")

type Zone struct{ ID, Name string }
type Record struct {
    ID      string `json:"id"`
    Type    string `json:"type"`
    Name    string `json:"name"`
    Content string `json:"content"`
    Proxied bool   `json:"proxied"`
    Comment string `json:"comment"`
}
// Managed reports whether oak created the record.
func (r Record) Managed() bool { return r.Comment == ManagedComment }

type Client struct {
    BaseURL string       // "" means the Cloudflare default
    Token   string
    HTTP    *http.Client // nil means a client with a 10s timeout
}

func (c *Client) FindZone(ctx context.Context, host string) (Zone, error)
func (c *Client) GetRecord(ctx context.Context, zoneID, host string) (*Record, error) // nil, nil when none
func (c *Client) CreateCNAME(ctx context.Context, zoneID, host, target string) (Record, error)
func (c *Client) ReplaceRecord(ctx context.Context, zoneID, recordID, host, target string) (Record, error)
func (c *Client) DeleteRecord(ctx context.Context, zoneID, recordID string) error
```

- `FindZone` tries `host`, then each parent (`a.b.example.com` →
  `b.example.com` → `example.com`), stopping before a single label; first
  non-empty result wins; none → `ErrNoZone`.
- `GetRecord` returns the first record of type CNAME, A or AAAA for the
  exact name (ignore TXT/MX etc.).
- Non-2xx or `success:false` → error that includes Cloudflare's error
  messages but **never the token**.

**Step 1: failing tests** with an `httptest.Server` fake that asserts the
bearer token and serves canned responses:
- zone lookup walks parents (`www.misesnag.app` finds zone `misesnag.app`
  on the second request) and returns `ErrNoZone` when nothing matches;
- `GetRecord` returns nil for no records, skips a TXT record, returns the CNAME;
- `CreateCNAME` sends the exact body above (decode and compare);
- `ReplaceRecord` uses PUT to the record's URL;
- `DeleteRecord` uses DELETE;
- an API error (`success:false`, code 9109 "Invalid access token") surfaces
  the message, and the error string does not contain the token.

**Steps 2–4:** run `go test ./internal/cfdns/` FAIL → implement → PASS.

**Step 5:** commit `feat(cfdns): minimal Cloudflare DNS client`.

---

### Task 3: domain logic in the daemon

**Files:**
- Create: `internal/daemon/domains.go`, `internal/daemon/domains_test.go`
- Modify: `internal/daemon/deploy.go` (`Deployer` fields, `applyTunnel`,
  `Destroy`)

**Deployer gains:**

```go
// DNS manages Cloudflare records for custom domains; nil means DNS
// management is off (no token configured) and DNS statuses are reported
// as "unknown" with manual instructions.
DNS DNSClient
```

```go
// DNSClient is the subset of *cfdns.Client the daemon uses, so tests can
// substitute a fake.
type DNSClient interface {
    FindZone(ctx context.Context, host string) (cfdns.Zone, error)
    GetRecord(ctx context.Context, zoneID, host string) (*cfdns.Record, error)
    CreateCNAME(ctx context.Context, zoneID, host, target string) (cfdns.Record, error)
    ReplaceRecord(ctx context.Context, zoneID, recordID, host, target string) (cfdns.Record, error)
    DeleteRecord(ctx context.Context, zoneID, recordID string) error
}
```

**Types and errors (`domains.go`):**

```go
type DNSStatus struct {
    Status  string `json:"status"`
    Target  string `json:"target,omitempty"`
    Managed bool   `json:"managed"`
    Detail  string `json:"detail,omitempty"`
}
type DomainInfo struct {
    Hostname string    `json:"hostname"`
    URL      string    `json:"url"`
    Source   string    `json:"source"`
    DNS      DNSStatus `json:"dns"`
}

var (
    ErrAppNotFound       = errors.New("app not found")
    ErrInvalidHostname   = errors.New("invalid hostname")
    ErrHostnameReserved  = errors.New("hostname is reserved")
    ErrHostnameTaken     = errors.New("hostname is served by another app")
    ErrDomainNotFound    = errors.New("hostname is not one of this app's domains")
    ErrNotPanelDomain    = errors.New("only domains added in the panel can be removed here")
    ErrRecordElsewhere   = errors.New("record points elsewhere; pass replace to take it over")
    ErrDNSDisabled       = errors.New("DNS management is not configured")
)
```

Wrap these with the specific hostname/app in messages
(`fmt.Errorf("%w: %s is used by %s", ErrHostnameTaken, host, other)`); the
API maps them with `errors.Is`.

**Functions:**

```go
func (d *Deployer) tunnelTarget() string // d.TunnelID + ".cfargotunnel.com"; "" when TunnelID is unset
func (d *Deployer) defaultHostname(app string) string // app + "." + d.Domain
func (d *Deployer) appHostnames(app string) ([]DomainInfo, error) // default, oak.toml, panel; no DNS lookups; URL = "https://" + host
func (d *Deployer) ListDomains(ctx context.Context, app string) ([]DomainInfo, error)
func (d *Deployer) AddDomain(ctx context.Context, app, host string) (DomainInfo, error)
func (d *Deployer) RemoveDomain(ctx context.Context, app, host string) (DomainInfo, error)
func (d *Deployer) PointDNS(ctx context.Context, app, host string, replace bool) (DomainInfo, error)
func (d *Deployer) dnsStatus(ctx context.Context, host string) DNSStatus
```

`appHostnames`: `ErrAppNotFound` if `Store.AppConfig` fails with not-found
(check how `AppConfig` reports it: the message ends in `not found`; prefer
adding a `store.ErrAppNotFound` sentinel in Task 1's file if cleaner, and use
`errors.Is`). Use `d.appConfig(app)` for `oak.toml` domains and
`Store.AppDomains` for panel domains. Lowercase hostnames before comparing.

`dnsStatus(host)` — the algorithm, in order:
1. `d.DNS == nil` → host under `d.Domain` (equal to it or ends with
   `"."+d.Domain`) → `wildcard`; otherwise `unknown` with detail
   `"DNS management is off: create a CNAME <host> → <target> (proxied)"`.
2. `FindZone` → `ErrNoZone`: under `d.Domain` → `wildcard`, else `no_zone`
   with the same manual-record detail. Other error → `unknown`, detail = err.
3. `GetRecord` → error → `unknown`. nil → under `d.Domain` → `wildcard`,
   else `missing`.
4. Record exists: `Target = rec.Content`, `Managed = rec.Managed()`.
   `rec.Type == "CNAME"` and `strings.EqualFold(rec.Content, target)` → `ok`,
   else `elsewhere`.

Each lookup gets its own `context.WithTimeout(ctx, 5*time.Second)`.
`ListDomains` runs `dnsStatus` for all hostnames concurrently
(`sync.WaitGroup`, results written by index) and returns them in
`appHostnames` order. The default hostname is always `wildcard` without an
API call.

`AddDomain` order:
1. lowercase; `appconfig.ValidDomain` else `ErrInvalidHostname`.
2. app exists, else `ErrAppNotFound`.
3. reserved: `oakberryio.<Domain>`, any `d.StaticRoutes[i].Hostname`, or
   `<other>.<Domain>` for any other app in `Store.Apps()` →
   `ErrHostnameReserved`. Its own default hostname or one of its own
   `oak.toml`/panel hostnames → `ErrHostnameTaken` with "already served by
   this app".
4. served by another app: any other app's `oak.toml` domains, or
   `Store.AllAppDomains()` → `ErrHostnameTaken`.
5. `Store.AddAppDomain` (map `store.ErrDomainTaken` → `ErrHostnameTaken`).
6. `d.applyTunnel(ctx)`: an error that `errors.Is(err, tunnel.ErrRestart)`
   is logged and ignored, exactly like deploy does; any other error is
   returned after rolling back the row (`RemoveAppDomain`) and re-applying.
7. DNS: if `d.DNS != nil` and the target is set, look the record up; if
   missing (and the host is not under `d.Domain`), `CreateCNAME`. Never
   replace. Return the resulting `DomainInfo` with a fresh `dnsStatus`;
   a DNS failure is reported in `DNS.Detail`, never as an error.

`RemoveDomain`: `ErrDomainNotFound` if the host isn't one of the app's;
`ErrNotPanelDomain` if its source isn't `panel`. Remove the row, re-apply
the tunnel (same `ErrRestart` rule). Then, if `d.DNS != nil`: find zone +
record; delete it **only if** `rec.Managed()` **and** its content equals
the tunnel target; set `Detail` to `"DNS record deleted"`,
`"DNS record left in place: not created by oak"`, or the error.

`PointDNS`: `ErrDNSDisabled` if `d.DNS == nil` or target is `""`;
`ErrDomainNotFound` if not the app's; `ErrHostnameReserved` for the default
hostname (the wildcard covers it). Find zone (`ErrNoZone` → return a
`DomainInfo` with status `no_zone`, no error). Record missing →
`CreateCNAME`; record `ok` → no-op; record elsewhere → `replace` false →
`ErrRecordElsewhere` (message includes the current content), true →
`ReplaceRecord`. Return a fresh `dnsStatus`.

**Modify `applyTunnel`:** after each running app's `oak.toml` domains,
append a route per `Store.AppDomains(m.App)` to the same service. Load them
once per app, not once per machine (an app may have several running
machines during a deploy; dedupe hostnames).

**Modify `Destroy`:** call `d.Store.DeleteDomainsForApp(app)` before
`DeleteApp` (foreign key). Do not touch DNS.

**Step 1: failing tests** (`domains_test.go`), using `testDeployer`, a
`fakeDNS` implementing `DNSClient` with an in-memory record map and call
log, `d.Domain = "example.com"`, `d.TunnelID = "tid"`, a temp
`TunnelConfig` (as `TestApplyTunnelRoutesCustomDomainsToSameService` does;
on macOS the cloudflared restart fails with `ErrRestart`, which must be
tolerated):
- `ListDomains` returns default (wildcard, no API call), oak.toml and panel
  entries with the right sources and URLs.
- status mapping: missing, ok, elsewhere (with target and managed=false),
  no_zone, unknown on API error, wildcard for `x.example.com` with no
  record, and the `DNS == nil` manual-instruction detail.
- `AddDomain`: invalid → `ErrInvalidHostname`; `oakberryio.example.com`,
  a static route host and `other.example.com` → `ErrHostnameReserved`;
  another app's oak.toml domain and panel domain → `ErrHostnameTaken`;
  success creates exactly one CNAME with the managed comment and target
  `tid.cfargotunnel.com`; an existing record pointing elsewhere is **not**
  replaced and the result says `elsewhere`; a failing `CreateCNAME` still
  adds the domain and puts the error in `Detail`.
- after `AddDomain` on a deployed app with a service port, the tunnel
  config file contains the new hostname.
- `RemoveDomain`: oak.toml host → `ErrNotPanelDomain`; deletes a managed
  record pointing at the tunnel; leaves an unmanaged one and says so; the
  hostname leaves the tunnel config.
- `PointDNS`: `replace=false` on elsewhere → `ErrRecordElsewhere` and no
  write; `replace=true` → one `ReplaceRecord`; missing → create; `DNS=nil`
  → `ErrDNSDisabled`; default hostname → `ErrHostnameReserved`.
- `Destroy` removes the app's domains (extend or add next to
  `TestDestroyRemovesRowsFilesAndDropsTunnelRoute`).

**Steps 2–4:** FAIL → implement → `go test ./internal/daemon/` PASS, and
`go vet ./...` clean.

**Step 5:** commit `feat(daemon): app domains with Cloudflare DNS management`.

---

### Task 4: HTTP API

**Files:**
- Modify: `internal/daemon/api.go` (`Mux`, new handlers, `handleApps`)
- Test: `internal/daemon/api_test.go`

Register in `Mux()` next to the other `/apps/{name}/…` routes:

```go
mux.HandleFunc("GET /apps/{name}/domains", a.handleListDomains)
mux.HandleFunc("POST /apps/{name}/domains", a.handleAddDomain)
mux.HandleFunc("DELETE /apps/{name}/domains/{hostname}", a.handleRemoveDomain)
mux.HandleFunc("POST /apps/{name}/domains/{hostname}/dns", a.handlePointDNS)
```

Every handler validates `name` with `appconfig.ValidName` first (400),
decodes JSON bodies with `json.NewDecoder(r.Body).Decode` (400 on error),
and maps errors with one helper:

```go
func domainErrorStatus(err error) int // ErrInvalidHostname→400; ErrAppNotFound, ErrDomainNotFound→404;
// ErrHostnameReserved, ErrHostnameTaken, ErrNotPanelDomain, ErrRecordElsewhere→409; ErrDNSDisabled→503; else 500
```

Respond with `http.Error(w, err.Error(), status)` on error, JSON otherwise
(`201` for add, `200` for the rest).

`handleApps` with `detail=1`: keep `store.AppInfo`'s `name`/`owner` and add
`url` (`https://<app>.<Domain>`, `""` when `Domain` is unset) and
`domain_count` (oak.toml + panel domains). Build a small response struct in
`api.go` rather than changing `store.AppInfo`. The plain `/apps` list is
unchanged (the CLI depends on it).

**Step 1: failing tests:** one table test per endpoint for the status
mapping (400 bad name, 404 unknown app, 409 reserved, 409 delete oak.toml,
409 replace gate, 503 DNS off, 201/200 happy paths with decoded bodies),
using `testDeployer` + `fakeDNS` from Task 3; and `TestAppsDetailIncludesURLAndDomainCount`.

**Steps 2–4:** FAIL → implement → PASS.

**Step 5:** commit `feat(api): domain endpoints and app URLs`.

---

### Task 5: configuration and wiring

**Files:**
- Modify: `internal/daemon/daemon.go` (`Config`, `New`)
- Test: `internal/daemon/daemon_test.go`

```go
// CloudflareTokenFile is a root-only file holding a Cloudflare API token
// with Zone:Read and DNS:Edit, used to manage DNS records for app domains.
// Empty disables DNS management; everything else still works.
CloudflareTokenFile string `toml:"cloudflare_token_file"`
```

In `New`, after the static routes: if set, read the file and
`strings.TrimSpace` it; on read error or an empty token, `log.Printf` a
warning that names the file (never the token) and leave `deployer.DNS` nil;
otherwise `deployer.DNS = &cfdns.Client{Token: token}`.

**Tests:** follow the existing `daemon_test.go` pattern that calls `New`
with a temp `DataDir`: token file present → `Deployer.DNS != nil`; missing
file → `New` succeeds and `DNS == nil`; unset → nil.

Commit `feat(oakd): cloudflare_token_file setting`.

---

### Task 6: documentation

**Files:** `docs/host.md`, `README.md`

- `docs/host.md`: a "Domains and DNS from the panel" section: creating the
  token (Zone:Read + DNS:Edit, scoped to the zones you use), saving it as
  `/etc/oak/cloudflare.token` with mode 0600, the `oakd.toml` key, that
  restarting oakd reboots every microVM, what each DNS status means, and
  that oak never replaces a record without an explicit replace and only
  deletes records carrying the `managed-by: oakberryio` comment. Update the
  existing custom-domains text to mention the panel alternative.
- `README.md`: one bullet under "What you get" and the four endpoints if
  the README lists endpoints.

Commit `docs: domains and DNS management`.

---

### Task 7: panel client and fake oakd

**Files:**
- Modify: `lib/oak_panel/oakd.ex`, `test/support/fake_oakd.ex`
- Test: `test/oak_panel/oakd_fake_oakd_test.exs`

Client functions (follow `destroy/1`'s `request/4` + status matching;
`URI.encode_www_form/1` the hostname path segment):

```elixir
@spec domains(String.t()) :: {:ok, [map()]} | {:error, term()}
@spec add_domain(String.t(), String.t()) :: {:ok, map()} | {:error, term()}
@spec remove_domain(String.t(), String.t()) :: {:ok, map()} | {:error, term()}
@spec point_dns(String.t(), String.t(), boolean()) :: {:ok, map()} | {:error, term()}
```

Decode a `DomainInfo` into `%{hostname:, url:, source:, dns: %{status:,
target:, managed:, detail:}}` with atoms only for the fixed `source` and
`status` vocabularies (map unknown strings to `:unknown`; never
`String.to_atom` on input). A non-2xx returns
`{:error, {:oakd_error, status, body}}` so the LiveView can show oakd's
message. Extend `decode_app/1` with `url` (default `""`) and
`domain_count` (default `0`) so older oakd builds still decode.

Fake oakd: add routes for the four endpoints driven by opts:
`domains: %{"myapp" => [DomainInfo JSON maps]}`, `add_domain_outcome`,
`remove_domain_outcome`, `point_dns_outcome` (each `{:ok, map}` or
`{:error, status, body}`), and record the last request body so tests can
assert `replace` was sent (e.g. send the decoded body to a test pid passed
in opts as `:notify`).

**Tests:** each function against the fake: success decode, error mapping,
`point_dns(…, true)` sends `{"replace": true}`.

Commit `feat(oakd client): domain endpoints`.

---

### Task 8: Domains card on the app page

**Files:**
- Modify: `lib/oak_panel_web/live/app_live.ex`
- Test: `test/oak_panel_web/live/app_live_test.exs`

- Load domains with `assign_async(:domains, fn -> … end)` in `mount` (and on
  a `refresh_domains` event); do **not** add domains to the 3-second
  `:refresh` loop (every load hits Cloudflare).
- Render a card below the machines table: hostname as
  `<a href={d.url} target="_blank" rel="noopener">`, source badge, status
  badge (`badge-success` ok/wildcard, `badge-warning` elsewhere/missing,
  `badge-ghost` no_zone/unknown) with `title={d.dns.detail}`; show the
  target for `elsewhere`. Loading and failed states via `<.async_result>`.
- Admin-only (`socket.assigns.current_user.is_admin`) controls, and every
  handler re-checks admin before calling oakd (mirror `with_permission`'s
  shape, but admin-only, not owner):
  - add form (`phx-submit="add_domain"`, input `hostname`) with oakd's error
    message shown inline;
  - "Create record" on `missing` → `point_dns(name, host, false)`;
  - "Point to oak" on `elsewhere` →
    `data-confirm="#{host} currently points to #{target}. Point it to oak? Live traffic will move."`
    → `point_dns(name, host, true)`;
  - "Remove" on `source == :panel` with a `data-confirm` → `remove_domain`;
    oak.toml rows show "edit oak.toml to remove";
  - "Refresh".
  After any action, reload the domains and flash oakd's `dns.detail` when
  present.

**Tests** (fixture via `start_fake_oakd(domains: …)`):
- renders default/oak.toml/panel rows with links and status badges;
- non-admin owner sees the rows but no Add/Remove/Point/Create controls, and
  forging `add_domain`/`point_dns` events does not call oakd;
- admin adds a domain (fake returns the new row) and it appears;
- add error (409 body) is shown inline;
- "Point to oak" button carries the confirm text and sends `replace: true`;
- "Create record" sends `replace: false`;
- remove only offered on panel rows.

Commit `feat(panel): domains card with DNS status`.

---

### Task 9: URL column on the apps list

**Files:**
- Modify: `lib/oak_panel_web/live/apps_live.ex`
- Test: the apps list LiveView test (find it under `test/oak_panel_web/live/`;
  create `apps_live_test.exs` following `app_live_test.exs` if none)

Add a `URL` column: link to `app.url` (new tab) when non-empty, plus
`+N` when `domain_count > 0`; `—` when `url` is empty.

**Tests:** link rendered with the URL; `+2` shown for `domain_count: 2`;
empty url renders `—`.

Commit `feat(panel): app URL column`.

---

## Final verification

1. `go test ./... && go vet ./...` in oakberryio; `mix test && mix format --check-formatted` in oak-panel.
2. Review the whole diff of both branches against the design doc.
3. Rollout (operator, not part of the code tasks): see the design doc. The
   Cloudflare token is the operator's to create; oakd restarts reboot every
   microVM.

## Known limits (accepted)

- A deploy whose `oak.toml` lists a hostname another app already serves is
  not rejected; that was true before this change and is out of scope.
- Hostname uniqueness across `oak.toml` and panel domains is checked in
  code, not by a constraint, so a deploy racing an add could create a
  duplicate route. Single-operator box; acceptable.
