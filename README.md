# Proxy-in-a-Box

[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go)](https://go.dev)
[![Go Report Card](https://goreportcard.com/badge/github.com/naiba/proxyinabox)](https://goreportcard.com/report/github.com/naiba/proxyinabox)

Automatic proxy pool for web scraping. Crawls proxies from YAML-defined sources, validates them, and provides HTTP/HTTPS proxy servers with automatic rotation and TLS fingerprint spoofing.

[中文说明](README_zh.md)

## Features

- **YAML-driven sources** — All proxy sources defined as YAML configs with Lua scripting for complex logic
- **Headless browser scraping** — Render JavaScript pages on demand with [Moli](https://github.com/lexmount/moli). Ordinary lists use Go HTTP.
- **Auto-validation** — Concurrent proxy verification with configurable worker pool
- **Smart rotation** — Automatic proxy assignment based on domain and IP limits
- **TLS fingerprint spoofing** — Uses uTLS to mimic Chrome browser fingerprints
- **MITM support** — Built-in man-in-the-middle proxy for HTTPS traffic
- **SQLite storage** — Lightweight embedded database, no external dependencies

## Quick Start

### Docker (Recommended)

```yaml
# docker-compose.yml
services:
  proxy-in-a-box:
    image: ghcr.io/naiba/proxy-in-a-box
    restart: unless-stopped
    volumes:
      - ./data:/app/data
    ports:
      - "8080:8080"   # HTTP proxy
      - "8081:8081"   # HTTPS proxy
      - "8083:8083"   # Dashboard + API
```

### From Source

```bash
go install github.com/naiba/proxyinabox/cmd/proxy-in-a-box@latest
mkdir -p data/sources
# Create data/pb.yaml and data/sources/*.yaml (see below)
proxy-in-a-box
```

## Usage

```
Usage:
  proxy-in-a-box [flags]
  proxy-in-a-box [command]

Available Commands:
  test-source    Test a single proxy source YAML file (fetch + verify availability)

Flags:
  -c, --conf string   config file (default "./data/pb.yaml")
  -p, --ha string     http proxy server addr (default "0.0.0.0:8080")
  -s, --sa string     https proxy server addr (default "0.0.0.0:8081")
  -m, --ma string     management/dashboard addr (default "0.0.0.0:8083")
  -h, --help          help for proxy-in-a-box
```

### Test a Source

```bash
proxy-in-a-box test-source data/sources/my-source.yaml [-w 20]
```

Fetches proxies from the specified source YAML file and verifies their availability. Use `-w` to set concurrent verification workers (default: 20).

Configure your application to use the proxy:

```
HTTP Proxy:  http://127.0.0.1:8080
HTTPS Proxy: https://127.0.0.1:8081
```

Management Dashboard & API:

```
GET /             — Web dashboard (pool, verification backlog, quarantined retries, source status)
GET /stat         — Pool statistics (plain text)
GET /get          — Get one available proxy
GET /api/stats    — Pool statistics (JSON: available/quarantined totals, request/maintenance stats, process runtime and crawler load)
GET /api/proxies  — Full proxy list (JSON)
GET /api/sources  — Source fetch statuses including consecutive_empty_fetches (JSON)
```

`maintenance` reports healthy proxies due for checking, quarantined proxies ready for retry or still waiting (including IP locks), source errors and pending first fetches, and periodic/source-candidate check outcomes since process start. Check totals count checks, not individual HTTP retries, and reset on restart.

Every 5 minutes the scheduler scans for eligible endpoints. A healthy endpoint becomes due at its last check plus `verification.interval`; a quarantined one becomes due at its retry time. A later IP unlock delays either deadline. `oldest_due_seconds` reports the longest eligible wait. `overdue` counts endpoints waiting at least 10 minutes. After collecting 10 minutes of history at 5-minute intervals, any overdue checks turn the card yellow, and `max(20, 20% of available proxies)` overdue checks turn it red. Growth in the due count or a briefly full routine queue alone does not trigger a backlog alert.

With at least 10 routine checks in the last 60 minutes, the results turn red only if none succeeded or more than half failed while the overdue alert is red. Candidate checks are separate. Waiting retries turn yellow only after consecutive growth, at least a doubling, and `max(10, 10% of available proxies)`; larger threefold growth can turn red. Source errors turn red when at least half of the sources are failing. Runtime cards show CPU, RSS/heap, goroutines, file descriptors, worker activity, in-memory queues, network attempts, and response bytes. Recent counts and trends reset on restart.

## Configuration

`data/pb.yaml`:

```yaml
debug: true

sys:
  name: MyProxy
  proxy_verify_worker: 20    # shared network-concurrency limit for candidate and routine checks (default 20, max 256)

# HTTPS MITM decryption (default: false)
# When enabled, the proxy decrypts HTTPS traffic using a self-signed CA — clients must disable TLS verification or trust the CA.
# When disabled (default), HTTPS CONNECT requests are tunneled as-is — clients use standard TLS verification.
enable_mitm: false

# Upstream proxy resilience (all optional; defaults shown)
upstream:
  max_attempts: 5              # distinct exits for bodyless GET/HEAD/OPTIONS/TRACE and CONNECT setup (max 10)
  connect_timeout: 2s          # TCP connection timeout to an upstream proxy
  hedge_delay: 0s              # CONNECT: zero or omitted adapts by tier; positive fixes the delay, negative disables
  handshake_timeout: 7s        # CONNECT/SOCKS/TLS handshake timeout
  response_header_timeout: 12s # response-header timeout
  request_timeout: 20s         # timeout for one upstream HTTP attempt
  total_timeout: 20s           # shared HTTP forwarding / CONNECT setup budget; excludes established tunnels
  target_failure_ttl: 10m      # circuit-breaker TTL for one proxy/target pair

# Proxy health checks (all optional; defaults shown)
verification:
  interval: 2h                 # routine checks for available proxies
  deep_check_interval: 24h     # additional TLS interception probe
  retries: 2                   # attempts per health-check round
  candidate_timeout: 3s        # per candidate trace attempt; does not affect routine checks or deep TLS probes
  response_body_limit: 16384   # maximum health-check response bytes
  max_attempts_per_second: 50  # process-wide validation rate limit (maximum 1000)
  attempt_burst: 20            # token-bucket burst, capped at the rate limit
  routine_reserved_workers: 4  # omit to reserve about 1/5 of the workers (6 for a pool of 32)

# Source downloads (all optional; direct by default so bad proxies cannot delay them)
source_fetch:
  proxy_fallback: false         # try one random proxy after direct access fails
  retries: 2                    # direct attempts (maximum 5)
  timeout: 20s                  # timeout per attempt
  response_body_limit: 4194304  # source response-body limit (default 4 MiB)
  max_candidates_per_fetch: 200 # uniform per-source admission limit per fetch, maximum 10000

# Headless browser for JS-rendered pages (optional)
# Moli is included in the Docker image. For other installs, specify its path if needed.
moli:
  bin: moli                   # leave empty to search PATH
```

Failed endpoints back off for 30 minutes, 2 hours, 6 hours, and then 24 hours. Repeated candidates returned by a source respect the same delay instead of consuming bandwidth on every source refresh.

### Proxy requests and failure isolation

By default the proxy tries up to five different exits. Only bodyless safe methods and CONNECT setup can retry. Ordinary HTTP responses, including 403, 429 and 5xx, are forwarded without replay. A 407 quarantines the authenticating proxy. A rejected CONNECT destination only opens a circuit for that proxy/target pair.

Two consecutive independent connection or handshake failures within an hour suspend a single protocol/IP/port. Overlapping failures count once. A successful connection or health check resets the streak. After a one-minute cooldown, the next routine sweep checks the endpoint before restoring it. Business requests never trigger an IP-wide ban. Client cancellation and overall budget expiry do not penalize proxies.

Business routing tracks each protocol/IP/port independently of source yield. Each selection draws from preferred, regular and exploration tiers with initial probabilities of 70%, 20% and 10%. If that tier is unavailable, selection falls back in order: preferred, regular, exploration, degraded. Within a tier, recent success for the target, fast setup and low load improve priority. The same IP cannot be reused for one target within three seconds. Each endpoint allows three concurrent connections and four reservations per rolling three seconds. Established tunnels hold a slot until closed.

Preferred exits require at least three business successes, a success in the last 30 minutes, an effective success weight of at least 2.3, at least 80% weighted success and mean TCP plus proxy handshake time at most 1.2 seconds. Evidence halves every 30 minutes and each new observation discounts previous samples by another 12.5%. Transport failures demote an endpoint for ten minutes unless a business dial succeeds sooner. Routine verification resets the circuit streak but earns no business credit. Removed endpoints have to earn promotion again.

Every 30 seconds and on SIGINT or SIGTERM, the pool saves changed endpoint scores to SQLite in a batch. A crash can lose observations since the last successful write. Only success and failure weights, average setup timings and the most recent success and failure times are saved. On restart, the pool restores scores for available, unlocked endpoints with observations less than two hours old. It recomputes tiers including downtime. The first upgrade starts in exploration because there are no saved scores. Target preferences and circuits, active connections, rate windows and request counters are not restored.

The dashboard and `routing.scores` in `/api/stats` show scores restored at startup (`restored`), malformed scores skipped (`invalid`), failed saves since startup (`save_errors`) and the last successful write (`last_saved_at`, omitted until the first write). Failed saves leave in-memory routing intact and are retried at the next checkpoint.

CONNECT waits 550ms for a preferred exit, 350ms for a regular one or 250ms for an exploratory or degraded one before starting another dial. A positive `hedge_delay` keeps a fixed delay. At most two handshakes run at once and both count toward `max_attempts`. Only the winning tunnel carries client data. Canceled competitors are closed without reporting a failure. Regular HTTP requests never run in parallel.

The `routing` field of `/api/stats` shows occupied slots, limits and endpoint counts per tier. `reservations`, `dial_successes` and `transport_failures` accumulate by tier at selection time. Reservations include subsequently canceled dials; cancellations and destination rejections are not endpoint transport failures. See `request_stats.diagnostics.adaptive_hedge_ms` for adaptive delays. `/api/proxies` exposes `routing_tier`, `active_connections` and `business_setup_ms` (null without recent measurements) separately from verification delay. Target history is not exposed.

`hedged_dials` counts overlapping launches and `hedge_wins` counts those that established the client tunnel. Success is attributed to the winning launch number. Client cancellations are grouped by stage (`canceled_by_stage`), attempts started (array index starts at zero), and elapsed time (`canceled_after_buckets`: ≤1s, 1–3s, 3–5s, 5–10s, >10s, inclusive upper bounds).

SQLite uses WAL. Keep the data directory on local writable storage; copying only the live `.db` file can miss committed changes. The `database` field of `/api/stats` reports cumulative slow queries (≥200ms), read and write errors, busy errors (a subset), and pool and writer wait times.

`request_stats.diagnostics` in `/api/stats` contains lifetime (`all`) and rolling 60-calendar-minute (`recent_60m`) counts. Success means an HTTP response was forwarded or a CONNECT tunnel established, not necessarily an origin 2xx. `success_by_attempt` starts with first-try successes. `failure_reasons` includes errors recovered by retries; `retries_exhausted` and `budget_expired` count requests. P50/P95/P99 are approximate histogram upper bounds in milliseconds, including retries and failures but not tunnel lifetime.

### Candidate scheduling

Fetch intervals are measured from the start of each fetch. Slow downloads skip missed ticks rather than overlapping. Fetches continue even when all validators are busy. Each source holds one bounded batch of deduplicated candidates. Successful refreshes replace only unsent candidates; failed fetches leave the previous batch intact. Nonempty sources take turns sending one candidate at a time. Yield over the last 256 checks is for reporting only and never affects limits or order.

`/api/sources` reports the current `candidate_pending` count and cumulative `candidate_superseded` count per source. In `/api/stats`, `candidate_queue` is the sum of pending candidates across sources, excluding work already handed to validators. Shared concurrency and token-bucket limits still apply.

## Proxy Sources

Sources are YAML files in `data/sources/`. Ordinary HTTP fetches only parse final 2xx responses. All three source types validate IP addresses, ports (1–65535) and protocols. The dashboard reports an error after three consecutive successful fetches without valid endpoints and clears it on recovery.

### `text` — Plain text IP:Port lists

```yaml
name: example-text
type: text
url: "https://proxy-source.example/http.txt"
protocol: http
interval: 5m
```

### `json` — JSON API with field paths

```yaml
name: example-json
type: json
url: "https://proxy-source.example/api/proxies"
ip_field: "proxies.*.ip"
port_field: "proxies.*.port"
protocol_field: "proxies.*.protocol"
interval: 5m
```

### `script` — Lua scripts for complex logic

Lua globals: `fetch(url, headers?)`, `sleep(ms)`, `json_decode(str)`, `json_encode(table)`, `browser_fetch(url)`, `browser_eval(expression)`

```yaml
name: example-script
type: script
interval: 10m
script: |
  local proxies = {}
  for page = 1, 5 do
    sleep(3000)
    local body = fetch("https://proxy-source.example/pages/" .. page)
    if body then
      local match = string.match(body, "fpsList = (.-);%s*\n")
      if match then
        local list = json_decode(match)
        if list then
          for _, item in ipairs(list) do
            proxies[#proxies+1] = {ip = item.ip, port = item.port, protocol = "http"}
          end
        end
      end
    end
  end
  return proxies
```

### Browser-powered scraping (for JS-rendered pages)

Only the Lua browser helpers use Moli. `browser_fetch(url)` navigates a fresh page and returns the rendered `document.body.innerHTML`. `browser_eval(expression)` executes JavaScript on that page. Navigation and evaluation each have a 60-second deadline. The browser exits when the script finishes. `/api/stats` reports the number of running children in `processes.moli`. Text, JSON and Lua `fetch` do not require a browser.

When upgrading, remove the previous browser path setting. Set `moli.bin` only if Moli is not on PATH. On Linux amd64/arm64, `sh scripts/install-moli.sh /usr/local` installs the release used by the Docker image. It requires glibc, libstdc++, fontconfig and zlib.

```yaml
name: example-browser
type: script
interval: 30m
script: |
  local proxies = {}
  local html = browser_fetch("https://proxy-source.example/rendered-list")
  if not html then return proxies end
  local raw = browser_eval([[(function(){
    var rows = document.querySelectorAll('div.grid.min-w-\\[600px\\]');
    var r = [];
    for (var i = 0; i < rows.length; i++) {
      var ch = rows[i].children;
      if (ch.length >= 3) {
        var ip = ch[0].textContent.trim();
        if (/^\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(ip))
          r.push({ip: ip, port: ch[1].textContent.trim(), protocol: ch[2].textContent.trim().toLowerCase()});
      }
    }
    return JSON.stringify(r);
  })()]])
  if raw then
    local data = json_decode(raw)
    if data then
      for _, item in ipairs(data) do
        proxies[#proxies+1] = {ip = item.ip, port = item.port, protocol = item.protocol}
      end
    end
  end
  return proxies
```

## Architecture

```
                    ┌─────────────────────────────────────────┐
                    │           Proxy-in-a-Box                │
                    ├─────────────────────────────────────────┤
 Your App ────────► │  HTTP Proxy :8080 / HTTPS Proxy :8081  │
                    ├─────────────────────────────────────────┤
                    │              Proxy Pool                 │
                    │   ┌─────┐ ┌─────┐ ┌─────┐ ┌─────┐      │
                    │   │ IP1 │ │ IP2 │ │ IP3 │ │ ... │      │
                    │   └─────┘ └─────┘ └─────┘ └─────┘      │
                    ├─────────────────────────────────────────┤
                    │  YAML Sources   │ Validators            │
                    │  text/json/lua  │ (concurrent workers)  │
                    ├─────────────────────────────────────────┤
                    │       Moli (headless browser)            │
                    └─────────────────────────────────────────┘
                                     │
                                     ▼
                              ┌─────────────┐
                              │   SQLite    │
                              └─────────────┘
```

## Benchmark

```bash
ab -v4 -n100 -c10 -X 127.0.0.1:8080 https://target.example/resource
```

## Tech Stack

- **Language**: Go 1.25
- **Database**: SQLite (via `glebarez/sqlite` + GORM)
- **Scripting**: gopher-lua (Lua 5.1 VM)
- **Browser**: [Moli](https://github.com/lexmount/moli)
- **TLS**: uTLS for fingerprint spoofing
- **HTTP**: Standard library + custom MITM proxy

## License

MIT
