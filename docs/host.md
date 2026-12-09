# Host setup (Ubuntu Server 24.04)

Manual steps to prepare the box before `scripts/host-setup.sh` and before
`oakd` can run.

## 1. Enable virtualization in BIOS

Reboot into BIOS/UEFI setup and enable **SVM** (AMD) or **VT-x/VMX** (Intel).
Without this, `/dev/kvm` will not exist and Firecracker cannot boot microVMs.
`scripts/host-setup.sh` checks for both `svm`/`vmx` in `/proc/cpuinfo` and for
`/dev/kvm`, and refuses to continue if either is missing.

## 2. Run the bootstrap script

As root, with `OAK_DOMAIN` set to the domain apps will be served under:

```bash
OAK_DOMAIN=apps.example.com ./scripts/host-setup.sh
```

This is idempotent — safe to re-run. It installs Firecracker, the guest
kernel, the admin bridge `oak0` (`10.200.0.1`), nftables NAT/forwarding with
per-tenant isolation, a local Docker registry on `127.0.0.1:5000`,
`cloudflared`, and generates an `age` key at `/etc/oak/key` for secrets
encryption.

Networking is split per tenant: each owner gets its own `/24` and bridge
`oak<idx>` (`10.200.<idx>.0/24`, gateway `10.200.<idx>.1`), created by oakd on
demand; owner-less/admin apps stay on `oak0` (idx 0, `10.200.0.0/24`). The
generic `oak*` nftables ruleset drops cross-tenant traffic while allowing
intra-tenant and internet egress, and DNS answers are scoped to the requester's
own tenant. See `docs/plans/2026-09-15-phase-d-network-isolation-design.md`.

## 3. Authenticate and create the Cloudflare Tunnel

```bash
cloudflared tunnel login
cloudflared tunnel create oak
```

`tunnel create` prints a tunnel ID and writes credentials to
`~/.cloudflared/<tunnel-id>.json` (as root, `/root/.cloudflared/`). Note the
tunnel ID — it goes in `/etc/oak/oakd.toml` (`tunnel_id`).

Then install `cloudflared` as a systemd service reading the config file
`oakd` rewrites on every deploy (`tunnel_config` in `oakd.toml`, default
`/etc/cloudflared/config.yml`):

```bash
mkdir -p /etc/cloudflared
cat >/etc/cloudflared/config.yml <<EOF
tunnel: <tunnel-id>
credentials-file: /root/.cloudflared/<tunnel-id>.json
ingress:
  - service: http_status:404
EOF
cloudflared service install
systemctl enable --now cloudflared
```

`cloudflared service install` writes its own unit from the package, so
there's no `deploy/cloudflared.service` in this repo. `oakd` overwrites
`/etc/cloudflared/config.yml`'s `ingress:` list on every deploy and restarts
the service (see `internal/tunnel`); the placeholder ingress above is just
enough for the service to start before the first deploy.

### Rolling reload: `tunnel_connectors`

Restarting a single `cloudflared` drops every tunnel connection for about a
second, so every app returns 502/530 on each deploy. To avoid that, run two
connectors (replicas) on the same tunnel with the `oak-cloudflared@.service`
template unit, and list them in `oakd.toml`:

```toml
tunnel_connectors = [{unit = "oak-cloudflared@1", ready_url = "http://127.0.0.1:20251/ready"}, {unit = "oak-cloudflared@2", ready_url = "http://127.0.0.1:20252/ready"}]
```

After rewriting the config, `oakd` restarts the connectors one at a time, so
one is always connected. systemd considers a connector started after its first
edge connection, so `oakd` also polls its `ready_url` (cloudflared's `/ready`)
until it reports all 4 connections (up to 30s) before touching the next one;
an empty `ready_url` skips that wait. If a restart or the wait fails, `oakd`
stops there, the remaining connectors keep the previous config, and the deploy
fails with the old machines left running. `tunnel_connectors` defaults to a
single `cloudflared` unit (the service above), which keeps working but still
blips on every deploy.

New boxes set this up via `box.sh`. To migrate an existing box with a single
`cloudflared.service`, in this order (no gap: the new connectors start before
the old one stops):

```bash
sudo install -m644 deploy/oak-cloudflared@.service /etc/systemd/system/   # or `make install`
sudo systemctl daemon-reload
sudo systemctl enable --now oak-cloudflared@1 oak-cloudflared@2
# Both must answer 200 before the old connector goes away. `enable --now`
# can exit 0 even when the start failed, so check explicitly:
curl -fsS 127.0.0.1:20251/ready && curl -fsS 127.0.0.1:20252/ready
# add to /etc/oak/oakd.toml, ABOVE any [[static_routes]] table:
#   tunnel_connectors = [{unit = "oak-cloudflared@1", ready_url = "http://127.0.0.1:20251/ready"}, {unit = "oak-cloudflared@2", ready_url = "http://127.0.0.1:20252/ready"}]
sudo systemctl disable --now cloudflared
sudo systemctl restart oakd   # restarts every microVM
```

## 4. Point DNS at the tunnel

In the Cloudflare dashboard for the zone backing `OAK_DOMAIN`, add a wildcard
CNAME so every app subdomain routes through the tunnel:

```
*.apps.example.com  CNAME  <tunnel-id>.cfargotunnel.com
```

`oakd` renders `cloudflared`'s ingress config per-app (see Task 8); this DNS
record just needs to exist once, up front.

## 5. `/etc/oak/oakd.toml`

Sample config (see Task 8 for the fields `oakd` reads):

```toml
data_dir = "/var/lib/oak"
registry = "localhost:5000"
domain = "apps.example.com"
tunnel_id = "uuid"
tunnel_config = "/etc/cloudflared/config.yml"
tunnel_creds = "/root/.cloudflared/uuid.json"
key_file = "/etc/oak/key"
socket = "/run/oak/oak.sock"
log_dir = "/var/log/oak"
# api_token is required on every request to oakd's TCP listener
# (127.0.0.1:api_port, tunneled as oakberryio.<domain>) as "Authorization: Bearer
# <api_token>"; the unix socket at `socket` needs no token since it's
# trusted local access. Generate one with `openssl rand -hex 32`.
api_token = "change-me"
api_port = 7000
```

## Static routes

Besides the per-app routes it renders from running machines, `oakd` can also
expose a host-level service that isn't backed by any oakd-managed
machine -- e.g. the control panel -- through the same tunnel, at a fixed
hostname. Add one `[[static_routes]]` array-of-tables entry per service to
`oakd.toml`:

```toml
[[static_routes]]
hostname = "panel.apps.example.com"
service = "http://127.0.0.1:4000"
```

As with an app's custom `domains` entries in `oak.toml`, the operator still
creates the DNS record for `hostname` pointing at the tunnel (same CNAME
pattern as section 4), and TLS for it is the destination zone's own.

## Deploying updates to the box

`make install BOX=oak@<host>` builds the Linux binaries, copies them over, and
installs `oakd`/`oak-init`/`oak` plus the systemd units, then restarts `oakd`.
Two things to know:

- **Restarting `oakd` reboots every running microVM.** An `oakd` restart kills
  the Firecracker children, so on start it reconciles and boots a fresh VM for
  each `running` machine (with the current `/24` subnet + bridge). Expect a
  brief blip on every app during the deploy; the tunnel connectors are restarted too when the
  ingress is re-applied.
- **The nftables ruleset is not touched by `make install`.** The `oak*`
  per-tenant rules live in `/etc/nftables.d/oak.nft`, written by
  `scripts/host-setup.sh`. Re-run that (or re-apply the file with `nft -f`) when
  the isolation rules change. The `DOCKER-USER` mirror is in
  `oak-docker-forward.service`, which `make install` does restart.
- **oak-panel survives `oakd` restarts on its own.** It bind-mounts the socket
  *directory* `/run/oak`, so it follows the recreated socket with no manual
  bounce. Relaunch it (new image or run flags) with
  `oak-panel/scripts/run-panel.sh`, which reads secrets from a root-only
  `/etc/oak-panel.env`.

## 6. Pushing images from the Mac

`oak deploy` runs `docker build`/`docker push` from your Mac against the
box's local registry at `localhost:5000`, so it needs to be reachable at that
address locally. Before deploying, forward the port over SSH:

```bash
ssh -L 5000:localhost:5000 <box>
```

Leave that session open (or run it with `-fN` to background it) for the
duration of the `docker push`.

## Build-time arguments

`oak.toml`'s `[build.args]` table is passed to `docker build` as
`--build-arg` flags (one per entry, sorted by key for a stable command), for
Dockerfiles that bake values in at build time via `ARG`:

```toml
[build.args]
NEXT_PUBLIC_API_URL = "https://api.apps.example.com"
```

This is separate from `[env]`, which sets runtime environment variables in
the running machine; `[build.args]` values only exist during `docker build`
and must be re-declared as `ARG` in the Dockerfile to be baked into the
image.

## Custom domains

An app's default hostname is `<app>.<OAK_DOMAIN>`. To also serve it under
one or more of your own domains, list them in `oak.toml`:

```toml
domains = ["misesnag.app", "www.misesnag.app"]
```

Each entry is routed to the same service as the default hostname -- it does
not need to be a subdomain of `OAK_DOMAIN`. For each custom domain you still
have to, in that domain's own DNS/Cloudflare zone:

1. Add a `CNAME` (or `A`/`AAAA` via Cloudflare proxy) record pointing at
   `<tunnel-id>.cfargotunnel.com`, same as the wildcard record in step 4
   above.
2. Make sure that zone has TLS coverage for the hostname (e.g. a Cloudflare
   Universal SSL certificate, or your own) -- `oakd` only adds the ingress
   rule, it doesn't provision certificates outside `OAK_DOMAIN`'s zone.

You can also add and remove custom domains from the control panel, and have
oak create the DNS record for you; see [Domains and DNS from the
panel](#domains-and-dns-from-the-panel). Domains listed in `oak.toml` can only
be changed by editing `oak.toml` and redeploying.

## Domains and DNS from the panel

A panel admin can see every URL an app serves, add and remove domains, and
have `oakd` create the Cloudflare DNS record. Domains added this way are
stored separately from `oak.toml`, so a deploy never removes them. Deploys
never touch DNS.

DNS management is optional. Without it, adding a domain still routes it
through the tunnel and the panel shows the record to create by hand.

### 1. Create a Cloudflare API token

In the Cloudflare dashboard, create an API token with exactly two
permissions: **Zone / Zone / Read** and **Zone / DNS / Edit**. Scope it to
the zones you will use for custom domains (a token scoped to specific zones
only sees those zones).

### 2. Save it on the box and point `oakd` at it

```sh
install -m 0600 /dev/null /etc/oak/cloudflare.token
printf '%s\n' '<token>' > /etc/oak/cloudflare.token
```

Then add the key to `/etc/oak/oakd.toml`:

```toml
cloudflare_token_file = "/etc/oak/cloudflare.token"
```

Restart `oakd` to pick it up. **Restarting `oakd` reboots every microVM**, so
do it in a quiet moment. If the file is missing or empty, `oakd` logs a
warning naming the file and runs with DNS management off. The token is never
logged or returned by the API.

### What each DNS status means

| Status | Meaning |
|---|---|
| `ok` | A CNAME pointing at this box's tunnel exists. |
| `wildcard` | The hostname is under `OAK_DOMAIN`; the wildcard record covers it, no record is needed (every default hostname). |
| `missing` | No record exists. The panel offers **Create record**. |
| `elsewhere` | A record exists but points somewhere other than this box; the panel shows where. **Point to oak** takes it over, after a confirmation, because live traffic moves. |
| `no_zone` | The hostname's zone is not in the Cloudflare account the token sees. Create the record by hand. |
| `unknown` | DNS management is off, or the Cloudflare call failed; the detail says which, and includes the record to create by hand. |

### Safety rules

- `oakd` never replaces an existing DNS record unless you explicitly ask
  (**Point to oak**, which sends `replace: true`).
- `oakd` only deletes a record when removing a panel domain, and only if the
  record carries the comment `managed-by: oakberryio` **and** points at this
  box's tunnel. Records you made by hand are left in place.
- Destroying an app removes its panel domains and routes but leaves its DNS
  records.
- These hostnames are refused: `oakberryio.<OAK_DOMAIN>`, any static route
  hostname, another app's default hostname, and any hostname another app
  already serves.

### API

All behind the bearer token, like the rest of the API:

```
GET    /apps/{name}/domains
POST   /apps/{name}/domains                      {"hostname": "..."}
DELETE /apps/{name}/domains/{hostname}
POST   /apps/{name}/domains/{hostname}/dns       {"replace": false}
```
