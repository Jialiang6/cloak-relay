# SALUZI.md

This file provides guidance to Saluzi when working with code in this repository.

## What this project is

CloakRelay is a single-binary intranet HTTP/HTTPS forward proxy that hides a real
upstream proxy account. Clients (the team) authenticate to CloakRelay with one
shared username/password; CloakRelay re-originates traffic through a configured
upstream proxy using the real credentials, or connects directly if configured
that way. Real upstream credentials never leave the relay machine.

Design constraints that drive the implementation:

- Windows-first single executable, also runs on Linux/macOS. Terminal only.
- Hot switching: editing the config file reloads within ~0.5s; the local admin
  API applies changes immediately. New connections use the new settings;
  established CONNECT tunnels keep running.
- No external runtime dependencies. Only third-party code is `gopkg.in/yaml.v3`,
  which is vendored so builds work offline.

## Toolchain

Go 1.23+ is required. In this sandbox Go is not on `PATH`; it is installed at
`/home/bage/.local/toolchains/go/bin/go`. On a normal machine use `go` directly.

```sh
export PATH=/home/bage/.local/toolchains/go/bin:$PATH   # sandbox only
```

## Commands

```sh
go build -o cloakrelay .        # build for the host
go build -o cloakrelay.exe .    # Windows build (run on Windows or cross-compile)
go test ./...                   # all tests
go test ./internal/relay -run TestConnect -v   # a single test
go vet ./...                    # static checks
gofmt -l .                      # list unformatted files

# cross-compile a single static Windows binary from Linux
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -X main.version=1.0.0" -o cloakrelay.exe .
```

Dependencies are vendored (`vendor/`). If you change `go.mod`, run
`go mod tidy && go mod vendor` so offline builds keep working.

## CLI overview

```
cloakrelay init [flags]        create cloakrelay.yaml (generates shared password + admin token)
cloakrelay serve [-c FILE]     run the relay
cloakrelay check [-c FILE]     validate config and print a redacted summary
cloakrelay status [--json]     query the running relay's admin API
cloakrelay reload              reload the config file now
cloakrelay password [NEW]      hot-rotate the shared password (generates one if omitted)
cloakrelay use NAME            hot-switch the active upstream
cloakrelay upstream list       list named upstreams
cloakrelay upstream add NAME --url URL | --address HOST:PORT [--username U --password P]
cloakrelay upstream remove NAME
cloakrelay upstream test NAME [--target HOST:PORT]
cloakrelay genpass [--length N]
cloakrelay version
```

`--config` (or env `CLOAKRELAY_CONFIG`) selects the file. Admin commands read the
file only to discover `admin_listen` and `admin_token`; they never edit the file
directly. The running server persists changes for `password`/`use`/`upstream`
operations and rewrites the YAML (comments are not preserved by that rewrite).

## Architecture

Packages:

- `internal/config` — YAML schema, defaults, validation, endpoint resolution,
  redaction, atomic save. `Endpoint()` parses both `url: http://user:pass@host:port`
  and `address/username/password` forms; it adds default ports and rejects
  ambiguous config.
- `internal/relay` — the proxy. `Manager` owns the immutable `Runtime` snapshot
  (config + resolved active upstream + `*http.Transport`). The snapshot lives in
  `atomic.Pointer[Runtime]`; hot changes build a new Runtime, swap it, and close
  the old transport's idle connections. `Server` is the client-facing proxy
  handler.
- `internal/relay/limits.go` — `Stats`, per-IP concurrency limiters, token-bucket
  connection/request rate limiters, the accept-time `NewLimitListener`, the idle
  tunnel tracker and the log rate limiter.
- `internal/admin` — loopback control API (bearer token) plus the CLI client.
- `internal/cli` — command dispatch and terminal output.
- `main.go` — thin entry point; `version` is injected via ldflags.

Request flows in `internal/relay`:

- Plain HTTP: authenticate `Proxy-Authorization` (shared password), strip
  hop-by-hop and proxy headers, then `Transport.RoundTrip`. The transport's
  `Proxy` points at the upstream (without userinfo); the real
  `Proxy-Authorization` is set per request. Direct mode leaves `Proxy` nil.
- HTTPS: `CONNECT` is terminated by CloakRelay. It authenticates, dials the
  target (direct) or performs a `CONNECT host:port` handshake to the upstream
  proxy, replies `200 Connection Established`, then relays bytes with half-close
  on EOF.
- `101 Switching Protocols` (plain WebSocket): Go's transport returns the raw
  connection as `resp.Body`; the handler hijacks the client and relays both ways.

Security invariants (keep these intact):

- The real upstream username/password must never be sent to clients, written to
  logs, or returned by `/status` or `/config`. `config.Endpoint.String()` and the
  admin status struct intentionally emit only `scheme://host:port`.
- Always strip the client's `Proxy-Authorization` before forwarding. In upstream
  mode replace it with the real credentials; in direct mode send nothing.
- Authentication compares the password with `subtle.ConstantTimeCompare`; wrong
  username, wrong password, malformed and missing credentials produce byte-for-byte
  identical 407 responses.
- The admin API defaults to loopback and refuses a non-loopback bind unless
  `admin_allow_remote: true`. Every endpoint except `/healthz` requires the bearer
  token, and even authorized `/config` / `/status` responses are redacted.
- Never relay an upstream proxy `407` to a client: plain-HTTP forwarding turns it
  into an opaque `502`, and CONNECT failures report only the status code. This
  prevents an upstream error page from echoing its account.
- Do not read upstream response bodies into errors or logs. `connectThrough`
  deliberately discards them.
- Validate targets before dialing: `validHost` rejects `@`, `/`, `?`, `#`, control
  bytes, empty labels and bad ports, so a client cannot smuggle syntax into the
  upstream `CONNECT` request line. Only `http` and `CONNECT` are proxied;
  `file://`, `ftp://` and other schemes return 400.
- Sanitize config parse errors: never wrap `url.Parse` errors, because they can
  contain the raw URL including real credentials.
- `Config.Warnings()` flags a credential-bearing `http://` upstream (plaintext on
  the wire) and `skip_verify: true`.

DoS / resource-limit invariants (`internal/relay/limits.go`):

- `NewLimitListener` enforces concurrent connection caps plus global and per-IP
  connection *rate* limits before the HTTP server sees a connection; excess
  connections are accepted at the TCP layer and closed immediately.
- `ServeHTTP` applies global/per-IP request rate and in-flight caps, then a
  separate tunnel cap for CONNECT and HTTP Upgrade. Rejections return `429` with
  `Retry-After: 1`. Tunnels hold both a request and a tunnel slot.
- CONNECT/Upgrade tunnels are closed after `idle_tunnel_timeout` without traffic.
  Request bodies get an idle read deadline and response copies get an idle write
  deadline, so stalled uploads/downloads cannot hold slots forever.
- `http.Server.MaxHeaderBytes` bounds header memory; oversized headers return 431.
- Repeated auth-failure, upstream-failure and limit-rejection log messages are
  rate-limited (`logRateLimiter`) so an attacker cannot flood the log/disk.
- `/status` exposes active and rejected counters for connections, requests and
  tunnels. Use them to observe an attack and confirm clean recovery.

## Threat model / trust boundaries

What is protected, and verified by `internal/relay/leak_test.go` plus live
black-box probing: an ordinary team member who only has the proxy address, the
shared password, and network access to the proxy port cannot recover the real
upstream account. This holds for GET/POST/TRACE/etc. via the target, forged
`Proxy-Authorization` and `Connection` tokens, upstream 407 bodies, CONNECT error
paths, `file://` reads, admin API calls through the proxy (with no token or a
wrong token), auth-oracle probing, relay logs, and status/redacted-config output.

What is explicitly NOT protected:

- Anyone who can read the config file or obtains `admin_token` has full control.
  They can add an upstream that points at a server they control and harvest the
  real credentials from the relay's outbound traffic. Treat the config file and
  admin token as credentials of equal sensitivity; the file is written `0600`,
  and on Windows restrict its ACL.
- Anyone who can sniff the network path between the relay and an `http://`
  upstream can read the Basic credentials in transit. Prefer an `https://`
  upstream (supported, with optional `skip_verify` for self-signed certs) or
  isolate that link. The relay prints a startup warning for plaintext upstreams.
- OS-level access to the relay process or its filesystem.
- A malicious upstream proxy already possesses the real credentials; hiding them
  from clients is the goal, not from the upstream.

DoS boundaries:

- Protected: one abusive source cannot exhaust the relay. Its connections beyond
  the per-IP/global caps are closed, its requests/tunnels beyond the caps get 429,
  idle tunnels are reaped, oversized headers get 431, repeated logs are
  rate-limited, and memory/FD usage stays bounded. Other client IPs continue to
  be served normally, and the flooding IP recovers after cleanup (verified by
  `dos_test.go` and live Python churn probes).
- Normal concurrency is not mistaken for abuse. All of one machine's agents and
  subagents share a single source IP, and a search subagent may hold a tunnel
  or request per target host. The defaults therefore allow ~128 concurrent
  tunnels, 256 in-flight requests and a 400-connection burst *per IP*, and the
  global caps (1024 tunnels, 2048 requests, 4096 connections) are sized for a
  team. `concurrency_test.go` pins this: 64 simultaneous CONNECT tunnels, 128
  simultaneous plain-HTTP requests and a 300-connection burst from one IP must
  all succeed with defaults. If the whole team reaches the relay through one
  NAT IP, keep the per-IP caps a fraction of the global caps and raise both
  together; if clients are on distinct intranet IPs, the global caps are the
  effective limit.
- Not protected: a coordinated multi-IP volumetric flood (many source IPs and/or
  raw bandwidth/SYN flood). Such an attack can fill the *global* caps and deny
  new clients while it lasts, although the process stays alive and recovers.
  Handle this at the network edge: firewall/ACL the proxy port to the intranet,
  enable SYN cookies, rate-limit upstream, and tune `limits.max_connections`,
  `limits.max_requests`, `limits.max_tunnels` and the rate fields for the
  expected team size. The application-level caps are the last line of defense,
  not a replacement for network protection. Raising a per-IP cap above its
  global counterpart is rejected, and a tunnel always occupies both a request
  slot and a tunnel slot, so raise `max_tunnels*` together with `max_requests*`.

Hot-reload behavior to preserve:

- `Manager.ReloadFile` hashes file contents and ignores unchanged content, so a
  file written by an admin command does not cause a duplicate reload.
- Invalid edits are logged and the previous runtime keeps serving.
- Changing `listen` or `admin_listen` requires a restart; reload rejects it.
  Changing the admin token, auth password, upstreams, timeouts, limits or log
  level is applied live. `limits.max_header_bytes` is the exception: it is set
  on the `http.Server` at startup and needs a restart.

## Config shape

```yaml
listen: "0.0.0.0:8080"
admin_listen: "127.0.0.1:8081"
admin_token: "<>=16 chars>"
# admin_allow_remote: false

auth:
  username: "team"        # empty means accept any username
  password: "shared-secret"

active_upstream: "corp"   # must name an entry under upstreams

upstreams:
  corp:
    type: proxy           # direct | proxy
    url: "http://realuser:realpass@10.0.0.1:3128"
    # or: address + username + password
    # skip_verify: true   # self-signed TLS for an https:// upstream
  direct:
    type: direct

timeouts:
  dial: "15s"
  header: "30s"
  idle: "90s"

limits:
  max_connections: 4096
  max_connections_per_ip: 512           # one person's subagents share an IP
  max_connections_per_second: 2000      # global new-connection rate
  connection_burst: 4000
  max_connections_per_second_per_ip: 200
  connection_burst_per_ip: 400
  max_requests: 2048                    # in-flight, includes tunnels
  max_requests_per_ip: 256
  max_requests_per_second: 5000
  request_burst: 10000
  max_requests_per_second_per_ip: 500
  request_burst_per_ip: 1000
  max_tunnels: 1024                     # must be <= max_requests
  max_tunnels_per_ip: 128               # must be <= max_requests_per_ip
  idle_tunnel_timeout: "10m"
  request_idle_timeout: "5m"            # stalled uploads
  response_write_timeout: "2m"          # slow readers
  max_header_bytes: 65536               # requires a restart on change

log:
  level: "info"           # debug | info | warn | error
```

## Testing

Tests are end-to-end where it matters. `internal/relay/server_test.go` starts a
real `httptest` proxy and a real target server to cover plain HTTP, CONNECT/HTTPS,
an authenticating fake upstream proxy, hot password rotation/upstream switching,
and a raw `101` upgrade tunnel. `internal/config` covers parsing, validation and
redaction. `internal/admin` covers token auth and live mutations.
`internal/cli/cli_test.go` covers global flag placement.

`internal/relay/leak_test.go` is the adversarial credential-recovery suite. It
asserts that targets never observe proxy credentials for any method, that a
leaky upstream 407 (body and headers) is sanitized, that CONNECT failures do not
echo upstream bodies, that the admin API is unreachable through the proxy without
the token and stays redacted with it, that auth failures are indistinguishable,
that CONNECT target injection never reaches the upstream, that foreign schemes
are rejected, that HTTPS upstreams protect credentials (and verification is
enforced without `skip_verify`), and that logs contain no secrets. Run it with:

```sh
go test ./internal/relay -run TestLeak -v
```

`internal/relay/dos_test.go` is the DoS regression suite: it verifies global and
per-IP request/tunnel/connection caps, connection and request rate limits,
idle-tunnel reaping, stalled upload/download release (idle read/write
deadlines), header-size rejection, and recovery after cleanup.
`internal/relay/concurrency_test.go` is the opposite guard: with *default*
limits, 64 simultaneous CONNECT tunnels, 128 simultaneous plain-HTTP requests
and a 300-connection burst from one IP must all pass, so hardening never
throttles ordinary multi-subagent use. `internal/relay/limits_test.go` covers
the token buckets, IP limiter, log rate limiter and idle tracker directly. Run
them with:

```sh
go test ./internal/relay -run 'TestDoS|TestIPLimiter|TestConnectionRate|TestLogRate|TestIdleTracker' -v
```

When adding a feature, prefer extending these integration tests over testing
small helpers in isolation. Any new per-request resource must be acquired after
authentication and released on every return path; limits must be read from the
current `Runtime` snapshot so hot reload applies.
