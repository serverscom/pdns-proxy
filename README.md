# pdns-proxy

A compatibility layer that serves the [PowerDNS Authoritative HTTP API](https://doc.powerdns.com/authoritative/http-api/)
(v1) on top of the [Servers.com DNS API](https://developers.servers.com/api-documentation/v1/#tag/DNS-Domain),
using the official [`serverscom-go-client`](https://github.com/serverscom/serverscom-go-client).

Tools that speak PowerDNS work with Servers.com DNS unchanged; only the server URL changes. Examples: external-dns
(`--provider=pdns`), cert-manager and lego (`pdns`), octoDNS (`PowerDnsProvider`), the Terraform PowerDNS
provider and certbot-dns-powerdns.

```
PowerDNS client ──X-API-Key: <Servers.com token>──▶ pdns-proxy ──Authorization: Bearer <same token>──▶ api.servers.com
```

The proxy is stateless. The client's API key is your Servers.com API token, and it is passed through as is. One
instance can therefore serve any number of accounts, and Servers.com decides what each token may do.

## Installation

### Helm

```sh
helm repo add pdns-proxy https://serverscom.github.io/pdns-proxy/
helm repo update pdns-proxy
helm install pdns-proxy pdns-proxy/pdns-proxy \
  --namespace pdns-proxy --create-namespace
```

Or install the same chart from the OCI registry, without adding a repository:

```sh
helm install pdns-proxy oci://ghcr.io/serverscom/charts/pdns-proxy \
  --namespace pdns-proxy --create-namespace
```

The chart needs no credentials. See [`charts/pdns-proxy/values.yaml`](charts/pdns-proxy/values.yaml)
for the settings: `config.*` maps to the flags below, plus TLS, ingress and PDB options.

### Plain manifest

Each release ships a manifest rendered from the chart (Namespace, ServiceAccount, Service, Deployment):

```sh
kubectl apply -f https://github.com/serverscom/pdns-proxy/releases/latest/download/pdns-proxy-deploy.yaml
```

### Docker / binary

```sh
docker run -p 8081:8081 ghcr.io/serverscom/pdns-proxy:latest
# or download a binary from the releases page, or: make build && bin/pdns-proxy

curl -H "X-API-Key: $SC_TOKEN" localhost:8081/api/v1/servers/localhost/zones
```

The API key travels in a header: put the proxy behind TLS (or use `--tls-cert`/`--tls-key`) whenever it is
reachable from outside localhost.

| Flag / environment | Default | Description |
|---|---|---|
| `--listen` / `LISTEN_ADDR` | `:8081` | listen address (the PowerDNS webserver port) |
| `--tls-cert`, `--tls-key` / `TLS_CERT_FILE`, `TLS_KEY_FILE` | — | serve HTTPS |
| `--api-url` / `SC_API_URL` | `https://api.servers.com/v1` | Servers.com API endpoint |
| `--server-id` / `PDNS_SERVER_ID` | `localhost` | accepted `{server_id}` |
| `--pdns-version` / `PDNS_VERSION` | `4.9.0` | version reported in the server object |
| `--record-name-format` / `SC_RECORD_NAME_FORMAT` | `relative` | record names sent to Servers.com: `relative` (`www`, `@`) or `fqdn` (`www.example.com`) |
| `--default-email` / `DEFAULT_SOA_EMAIL` | `hostmaster@{zone}` | SOA email of created zones |
| `--default-ttl` / `DEFAULT_ZONE_TTL` | `0` (Servers.com default) | TTL of created zones |
| `--zone-cache-ttl` / `ZONE_CACHE_TTL` | `1m` | zone name → domain ID cache, `0` disables it |
| `--synthesize-apex` / `SYNTHESIZE_APEX` | `true` | add SOA/NS rrsets when Servers.com returns none |
| `--nameservers` / `FALLBACK_NAMESERVERS` | — | name servers used when delegation data is unavailable |
| `--request-timeout` / `REQUEST_TIMEOUT` | `60s` | time budget for the Servers.com calls of one request |
| `--retries` / `UPSTREAM_RETRIES` | `3` | attempts on 429/502/503/504 |
| `--verbose` / `VERBOSE` | `false` | debug logging |

## PowerDNS API coverage

| PowerDNS endpoint | Behaviour |
|---|---|
| `GET /api`, `GET /api/v1/servers[/{id}]` | static server object |
| `GET /servers/{id}/zones[?zone=]` | `GET /dns/domains` (all pages, `search_pattern`) |
| `POST /servers/{id}/zones` | `POST /dns/domains`, then the `rrsets`; the domain is removed again if they fail |
| `GET /zones/{zone}[?rrsets=&rrset_name=&rrset_type=]` | domain + `GET /records`, records grouped into rrsets by (name, type) |
| `PATCH /zones/{zone}` | rrset diff → `POST/PUT/DELETE /records` (see below); `REPLACE`, `DELETE`, and PowerDNS 5 `EXTEND`/`PRUNE` |
| `PUT /zones/{zone}` | accepted as a no-op for `Native`/`Master`; `Slave`, `masters`, DNSSEC → 422 |
| `DELETE /zones/{zone}` | `DELETE /dns/domains/{id}` |
| `GET /zones/{zone}/export` | zone file built from the records |
| `GET /servers/{id}/search-data` | walks zones and records (`*`, `?`, `max`, `object_type`) |
| `PUT …/notify`, `…/rectify`, `PUT /cache/flush` | succeed (`cache/flush?domain=` drops the proxy's cache entry) |
| `GET …/metadata`, `…/cryptokeys`, `/tsigkeys`, `/autoprimaries`, `/config`, `/statistics` | empty lists |
| writes to metadata/cryptokeys/tsigkeys/autoprimaries, `axfr-retrieve` | 422: no Servers.com counterpart |

Errors use the PowerDNS format `{"error": "..."}`: 422 for validation errors, 404 for unknown zones, 409 for zones
that already exist. A token rejected by Servers.com yields 401; Servers.com failures yield 502/504.

## Data mapping

**Names.** PowerDNS names are absolute, lower case and end with a dot (`www.example.com.`). As in PowerDNS, an rrset
name without the trailing dot or outside the zone is rejected with 422. By default names are sent to Servers.com
relative to the zone (`www`, `@`), the form used in the Go client fixtures. Names read back are accepted in both
forms: `@`, `www`, `www.example.com`.

**Zone IDs.** The zone name with its trailing dot. Characters outside `[A-Za-z0-9._-]` are encoded as `=XX`
(`0=2F24.2.0.192.in-addr.arpa.`).

**Record content:**

| Type | PowerDNS `content` | Servers.com `data` / `priority` |
|---|---|---|
| A / AAAA | `2001:db8::1` | same, canonical form |
| CNAME, NS, ALIAS | `host.example.net.` | `host.example.net` (no trailing dot) |
| MX | `10 mail.example.com.` | `data=mail.example.com`, `priority=10` |
| SRV | `10 5 5060 sip.example.com.` | `data="10 5 5060 sip.example.com"`, `priority=10` (as documented); a 3-field `data` is also understood when reading |
| TXT | `"v=spf1 -all"` or `"a" "b"` | quoted strings are unescaped (`\"`, `\\`, `\DDD`) and joined. Reading quotes the value again and splits it into 255-byte chunks |
| CAA | `0 issue "letsencrypt.org"` | same, canonical form |
| SOA, PTR | read only | managed by Servers.com, changes → 422 |
| others (DS, SSHFP, TLSA, …) | — | 422: not supported by Servers.com |

**TTL.** Servers.com keeps a TTL per record (`null` means the domain TTL), PowerDNS keeps one per rrset. Reading
reports the lowest TTL of the rrset's records; writing sets the rrset TTL on all of them.

**Serial.** Taken from the SOA when Servers.com returns one. Otherwise it is the Unix time of the latest record or
domain change.

**Not supported:** `disabled: true` (422), comments (accepted, dropped, always returned empty), DNSSEC, secondary
zones, TSIG.

## How PATCH works

Servers.com has neither rrsets nor transactions, so a PATCH becomes a sequence of per-record calls:

1. **Full validation first.** Names, types, changetypes, content, duplicate rrsets and records, `disabled` and
   single-record CNAMEs are checked, and so is the resulting state: a CNAME must not coexist with other types and is
   not allowed at the zone apex. Any error → 422, and nothing is sent to Servers.com.
2. **Minimal diff per rrset.** Records with unchanged content are kept; if only the TTL differs, a `PUT ttl` is sent.
   Records whose content changes are updated in place with `PUT`, which keeps their IDs and never leaves the name
   empty between a delete and a create. Extra records are deleted and missing ones created. Repeating the same PATCH
   makes no calls at all, which matters for tools like external-dns that sync continuously.
3. **Operation order:** all deletes, then updates, then creates. Replacing an A rrset with a CNAME in one PATCH
   therefore works.
4. **Rollback.** If a call fails, the calls already made are undone in reverse order: created records are deleted,
   deleted ones re-created, updated ones restored. An incomplete rollback is reported in the error message and logged.
5. **Serialization.** Changes to one zone run one at a time within a process. Changes made elsewhere (the customer
   portal, another instance) are not locked out; the diff is always computed from a fresh record list.

Retries: 429 is always retried. 502/503/504 and network errors are retried only for idempotent calls
(GET/PUT/DELETE); a POST is never re-sent, so no duplicate records are created.

## Client examples

```sh
# external-dns
external-dns --provider=pdns --pdns-server=https://pdns-proxy.example:8081 --pdns-api-key=$SC_TOKEN --domain-filter=example.com

# lego (DNS-01)
PDNS_API_URL=https://pdns-proxy.example:8081 PDNS_API_KEY=$SC_TOKEN lego --dns pdns -d example.com run
```

## Development

```
cmd/pdns-proxy            entry point: urfave/cli, Echo, slog, graceful shutdown
internal/pdns             PowerDNS API types
internal/convert          names, zone IDs, content ⇄ data/priority
internal/upstream         per-token serverscom-go-client pool, retries, error classification
internal/upstream/fakesc  in-memory Servers.com API for tests (Link pagination, error format)
internal/proxy            handlers, zone rendering, PATCH planner and executor
```

`make test` runs the integration tests: proxy → real Go client → fake Servers.com API.

`make lint-chart` lints the Helm chart; `make snapshot` runs the release locally without publishing anything.

### Releases

Push a stable tag such as `v1.2.3` to run [GoReleaser](.github/workflows/goreleaser.yml).

1. **goreleaser** builds binaries for linux/darwin (amd64, arm64) and pushes the multi-arch image
   `ghcr.io/serverscom/pdns-proxy:vX.Y.Z` (and `:latest`). The GitHub release is created as a draft.
2. **kind-test** installs the chart with that image in a kind cluster and checks that the PowerDNS API answers.
3. **chart-release** packages the chart with `version: X.Y.Z` and `appVersion: vX.Y.Z`, pushes it to
   `oci://ghcr.io/serverscom/charts/pdns-proxy`, attaches `pdns-proxy-X.Y.Z.tgz` and
   `pdns-proxy-deploy.yaml` to the draft, then publishes the release.
4. [Refresh Helm repository](.github/workflows/helm-pages.yml) runs on `main` after a successful release.
   It copies the original chart archives from all stable releases, builds `index.yaml` and deploys
   the [Helm repository](https://serverscom.github.io/pdns-proxy/) to GitHub Pages.

Retry a failed release while it is still a draft. To rebuild Pages after publication, run
**Refresh Helm repository** manually on `main`. Use a new tag for changes to a published version.

Pull requests run the Go tests and `goreleaser check`; chart changes also run `helm lint` and `helm template`.
In the repository, `charts/pdns-proxy/Chart.yaml` stays at `0.0.0`: the version comes from the tag.

## Known ambiguities

A few details of the Servers.com API are not fully specified by its documentation. The proxy reads both variants
wherever possible:

- record `name` format: relative (as in the Go client fixtures) or fully qualified. Writing is controlled by
  `SC_RECORD_NAME_FORMAT`;
- SRV `data`: four fields (as documented) or three, with the priority kept separately;
- storage of TXT values longer than 255 bytes and values that contain quotes;
- whether `GET /records` returns the SOA and apex NS records. If not, the proxy synthesizes them from
  `delegation_data`.
