# App domains and DNS from the panel — design

Date: 2026-12-08. Status: approved, ready to implement.

## Problem

- An app's URLs are not shown anywhere. oakd routes `<app>.<domain>` plus the
  `domains` in its `oak.toml`, but neither the API nor the panel lists them.
- Custom domains change only on deploy: oakd stores the whole `oak.toml` per
  app, and the next deploy replaces it.
- DNS records for custom domains are created by hand in Cloudflare.

## Goal

From the panel, an admin can see every URL an app serves, add and remove
domains, and have oak create the Cloudflare DNS record, without ever moving
live traffic unless they explicitly ask.

## Decisions

| Question | Decision |
|---|---|
| Scope | oak adds the tunnel route **and** creates the Cloudflare DNS record |
| Source of domains | `oak.toml` domains plus panel domains, stored separately, so a deploy never removes panel domains |
| Existing records | Never replaced without an explicit "Point to oak"; oak deletes only records it created |
| Where the logic lives | oakd (Go); the panel only displays and calls oakd |
| Deploys | Never touch DNS; `oak deploy` behaves exactly as before |
| Who can change domains | Panel admins only; everyone else sees them read-only |

## Architecture and data

### `internal/cfdns`

A small Cloudflare DNS client on the standard library:

- `FindZone(host)` tries the hostname's parent names against the account's
  zones until one matches (`www.misesnag.app` → zone `misesnag.app`).
- `GetRecord(host)`, `CreateCNAME(host, target)`,
  `ReplaceRecord(id, host, target)`, `DeleteRecord(id)`.
- Records are proxied CNAMEs to `<tunnel-id>.cfargotunnel.com` with the
  comment `managed-by: oakberryio`. Removal deletes a record only if it
  carries that marker.
- The API base URL is a field, so tests point it at an `httptest.Server`.

### Configuration

One optional key in `/etc/oak/oakd.toml`:

```toml
cloudflare_token_file = "/etc/oak/cloudflare.token"   # root-only, 0600
```

The token needs only Zone:Read and DNS:Edit. Unset, everything else still
works: routes are added and the panel shows the record to create by hand. If
the file is missing or unreadable at startup, oakd logs a warning and runs
with DNS management off. The token is never logged or returned.

### Data

```sql
CREATE TABLE IF NOT EXISTS app_domains (
  hostname TEXT PRIMARY KEY, app TEXT NOT NULL REFERENCES apps(name),
  created_at TEXT NOT NULL DEFAULT (datetime('now')));
```

An app's routed hostnames are its default `<app>.<domain>`, its `oak.toml`
domains, and its `app_domains` rows. Destroying an app deletes its rows but
not its DNS records.

### Rules on add

- Valid hostname (`appconfig.ValidDomain`).
- Not reserved: `oakberryio.<domain>`, any static route hostname, or another
  app's default hostname. App routes come before static routes in the
  cloudflared config, so without this an app domain could take over the
  panel's traffic.
- Not already served by another app, through the panel or `oak.toml`.
- The route is added first; DNS is a separate step whose failure leaves the
  domain added with the error as its status.

`applyTunnel` routes `app_domains` entries too, and every domain change
re-applies the tunnel.

## oakd API

All behind the existing bearer token.

| Endpoint | Behaviour |
|---|---|
| `GET /apps/{name}/domains` | Every hostname the app serves, with URL, source and live DNS status |
| `POST /apps/{name}/domains` `{"hostname"}` | Adds a panel domain, re-applies the tunnel, creates the DNS record if none exists. 201. |
| `DELETE /apps/{name}/domains/{hostname}` | Removes a panel domain, re-applies the tunnel, deletes the record only if oak created it. `oak.toml` and default hostnames: 409. |
| `POST /apps/{name}/domains/{hostname}/dns` `{"replace"}` | Creates the record, or replaces one pointing elsewhere only when `replace` is true. Any custom domain of the app. |

```json
{"hostname": "misesnag.app", "url": "https://misesnag.app",
 "source": "default | oak.toml | panel",
 "dns": {"status": "ok", "target": "…", "managed": true, "detail": ""}}
```

| Status | Meaning |
|---|---|
| `ok` | CNAME to this box's tunnel |
| `wildcard` | Under `*.<domain>`; no record needed (every default hostname) |
| `missing` | No record |
| `elsewhere` | Points somewhere else; `target` says where |
| `no_zone` | Not in the Cloudflare account |
| `unknown` | No token, or the Cloudflare call failed; `detail` explains, including the record to create by hand |

Lookups run live and in parallel with a 5-second timeout each; no cache.

## Panel

- **Apps list:** a URL column with the default URL (opens in a new tab), plus
  "+N" when the app has more domains.
- **App page:** a Domains card below the machines table, loaded with
  `assign_async` so Cloudflare never blocks the page. Each row: hostname link,
  source, DNS status badge (green `ok`/`wildcard`, amber `elsewhere`/`missing`,
  grey `no_zone`/`unknown`) with `detail` on hover, and actions:
  - **Create record** on `missing`, **Point to oak** on `elsewhere`. The
    latter confirms ("currently points to X; live traffic will move") and is
    the only path that sends `replace: true`.
  - **Remove** on panel domains only, with confirmation.
  - An Add field with inline errors, and a Refresh button.
  - Actions are shown to admins only.
- **Client:** `OakPanel.Oakd.domains/1`, `add_domain/2`, `remove_domain/2`,
  `point_dns/3`.

## Errors

- Cloudflare failures never fail a route change; they become the domain's
  status and the response's `dns.detail`.
- A cloudflared restart failure reuses `tunnel.ErrRestart`, as deploys do.

## Testing

- `internal/cfdns`: table tests against a fake Cloudflare API on
  `httptest.Server`: zone lookup by parent, create, replace, marker-guarded
  delete, API errors.
- `internal/store`: `app_domains` CRUD, uniqueness, cleanup on destroy.
- `internal/daemon`: the four endpoints with a fake DNS client, reserved and
  conflicting hostnames, 409 on `oak.toml` domains, the `replace` gate,
  `applyTunnel` routing panel domains.
- Panel: extend `test/support/fake_oakd_case.ex`; LiveView tests for card
  states, admin-only actions and the take-over confirmation.

## Rollout

1. Ship oakd. The table is created at startup; without the token key nothing
   changes. Restarting oakd reboots every microVM.
2. Create a Cloudflare token (Zone:Read, DNS:Edit), save it as
   `/etc/oak/cloudflare.token` (0600), add the key, restart oakd.
3. Ship the panel.
4. Document in `docs/host.md` and the README.

## Out of scope

Record types other than CNAME, DNS providers other than Cloudflare,
certificates outside Cloudflare, DNS during deploys, caching DNS status, and
`oak domains` CLI commands (easy to add on the new API later).
