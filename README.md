![CloakRelay mark: two endpoints joined through a central locked shield](assets/cloakrelay-mark.svg)

# CloakRelay

A single-binary HTTP/HTTPS forward proxy for intranet teams that hides real upstream proxy credentials behind one shared password.

[中文](README-zh.md) · **[Quick start](#quick-start)** · [See it work](#see-it-work) · [How it works](#how-it-works) · [Security and limits](#security-and-limits)

CloakRelay is for intranet administrators who control an upstream proxy account that should not be handed to every team member. Members only need the relay address, port, and one shared password. Rotating the password or switching upstreams does not require reconfiguring client machines.

## Quick start

You need Go 1.23+ to build (the result is one executable with no external runtime dependencies) and an upstream HTTP/HTTPS proxy URL with real credentials. If the relay host has direct internet access, the built-in `direct` mode also works.

1. Build the binary:

   ```sh
   go build -o cloakrelay .
   ```

2. Generate a config, replacing the sample upstream with your real one:

   ```sh
   ./cloakrelay init -c cloakrelay.yaml \
     --upstream "http://ops:sample-pw@10.0.0.1:3128"
   ```

   It prints the generated shared password and team proxy URL, shaped like `http://team:<shared-password>@<intranet-ip>:8080`.

3. Validate the config:

   ```sh
   ./cloakrelay check -c cloakrelay.yaml
   ```

4. Start the relay:

   ```sh
   ./cloakrelay serve -c cloakrelay.yaml
   ```

Expect `OK` with a redacted upstream address such as `http://10.0.0.1:3128` from `check`, and a log line containing `CloakRelay started` from `serve`. Next, send the proxy URL and shared password to the team and follow [Team proxy setup](#team-proxy-setup).

<details>
<summary>Windows build, direct mode, and config path</summary>

Cross-compile a single Windows binary from Linux:

```sh
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -X main.version=1.0.0" -o cloakrelay.exe .
```

On Windows, build with `go build -o cloakrelay.exe .` and replace `./cloakrelay` with `cloakrelay.exe` in later commands.

Omit `--upstream` during `init` to use `direct` mode, or edit `upstreams` and `active_upstream` in `cloakrelay.yaml`, or add named upstreams with `cloakrelay upstream add`.

Every command accepts `-c/--config PATH` or the `CLOAKRELAY_CONFIG` environment variable; without it, the relay reads `cloakrelay.yaml` in the current directory.

</details>

## See it work

Real output from `check` and `status` using a demo account. Neither the real upstream username nor password appears in the visible output:

```text
$ ./cloakrelay check -c cloakrelay.yaml
OK cloakrelay.yaml

listen            : 0.0.0.0:8080
admin_listen      : 127.0.0.1:8081
active_upstream   : corp (http://10.0.0.1:3128, credentials: true)
auth              : username "team"
timeouts          : dial 15s, header 30s, idle 1m30s
log level         : info

upstreams:
 * corp         http://10.0.0.1:3128 (credentials: true)
   direct       direct (credentials: false)

warning: upstream credentials are sent over plaintext HTTP to 10.0.0.1:3128; anyone who can sniff that network path can read them. Use an https:// upstream where possible.
warning: listen is bound to all interfaces; make sure this machine's intranet address is the one shared with the team
```

```text
$ ./cloakrelay status -c cloakrelay.yaml
CloakRelay dev
  config        : cloakrelay.yaml
  listen        : 0.0.0.0:8080
  admin         : 127.0.0.1:8081
  auth          : username "team"
  active        : corp
  generation    : 1
  uptime        : 1s
  log level     : info
  limits        : conns 4096/ip 512, requests 2048/ip 256, tunnels 1024/ip 128
  active        : connections 0, requests 0, tunnels 0
  rejected      : connections 0, requests 0, tunnels 0
  upstreams:
    NAME    TYPE    ENDPOINT              CREDENTIALS  ACTIVE
    corp    proxy   http://10.0.0.1:3128  yes          yes
    direct  direct  direct                no
```

<!-- TODO(author): add a short terminal GIF showing init, serve, and a real curl request through the relay. -->

## How it works

```text
Team member ──(intranet address + shared password)──> CloakRelay ──(real upstream credentials)──> Upstream proxy ──> Internet
```

CloakRelay only speaks HTTP proxying and `CONNECT` tunnels. It does not proxy SOCKS, FTP, or schemes such as `file://`.

- Clients authenticate to `listen` with the shared username and password. Missing, malformed, and wrong credentials all return the same `407` response.
- For plain HTTP, the client's `Proxy-Authorization` and hop-by-hop headers are stripped, then the relay forwards through the active upstream. In proxy mode it injects the real credentials; in `direct` mode it sends none.
- HTTPS starts with `CONNECT host:port`. After validating the target, the relay either dials it directly or opens a new `CONNECT` to the upstream, answers `200`, and relays bytes in both directions.
- Plain-text WebSocket upgrades (`101 Switching Protocols`) are hijacked and relayed in both directions.
- Config file edits are hot-reloaded within about 0.5 seconds: new connections use the new settings while established tunnels keep running. Changing `listen` or `admin_listen` needs a restart.

## Common commands

| Command | Purpose |
|---|---|
| `cloakrelay init` | Create a config file with a random shared password and admin token |
| `cloakrelay serve` | Start the proxy, local admin API, and hot reload |
| `cloakrelay check` | Validate config and print a redacted summary |
| `cloakrelay status [--json]` | Show runtime state and rate-limit counters |
| `cloakrelay reload` | Reload the config file now |
| `cloakrelay password [new]` | Hot-rotate the team shared password |
| `cloakrelay use NAME` | Hot-switch the active upstream |
| `cloakrelay upstream list\|add\|remove\|test` | Manage named upstreams |
| `cloakrelay genpass` | Generate a strong password |
| `cloakrelay version` | Print the version |

`status`, `use`, `password`, and `upstream` talk to the loopback-only admin API using the token from the config file, so by default they run on the relay host itself.

Day-to-day tips: saving `cloakrelay.yaml` applies most changes automatically; rotate the shared password with `cloakrelay password`; switch upstreams with `cloakrelay use corp`; test an upstream path with `cloakrelay upstream test corp`.

## Team proxy setup

The proxy protocol is HTTP, and HTTP and HTTPS share the same address and port. Split the URL printed by `init` into address, port, username, and shared password.

| Client | Where to set it |
|---|---|
| Windows | Settings → Network & Internet → Proxy → Manual proxy setup; enter the username and shared password on first use |
| macOS | System Settings → Network → Proxies → Web Proxy and Secure Web Proxy |
| Browsers | Most follow the system proxy; proxy extensions such as SwitchyOmega can also use the HTTP proxy directly |

```sh
# curl
curl -x "http://team:SHARED_PASSWORD@10.0.0.5:8080" https://go.dev

# Environment variables (Linux/macOS)
export HTTP_PROXY="http://team:SHARED_PASSWORD@10.0.0.5:8080"
export HTTPS_PROXY="$HTTP_PROXY"

# Environment variables (Windows PowerShell)
$env:HTTP_PROXY="http://team:SHARED_PASSWORD@10.0.0.5:8080"
$env:HTTPS_PROXY=$env:HTTP_PROXY

# Git
git config --global http.proxy "http://team:SHARED_PASSWORD@10.0.0.5:8080"
```

Replace `SHARED_PASSWORD` with the generated password. Escape URL-special characters such as `@` and `:` according to URL rules (for example `@` becomes `%40`). Leaving `auth.username` empty in the config makes the relay accept any username and check only the password.

## Configuration

```yaml
listen: "0.0.0.0:8080"
admin_listen: "127.0.0.1:8081"
admin_token: "<at least 16 characters>"
# admin_allow_remote: false

auth:
  username: "team"        # empty accepts any username
  password: "shared-password"

active_upstream: "corp"
upstreams:
  corp:
    type: proxy
    url: "http://realuser:realpass@10.0.0.1:3128"
    # or use address + username + password
    # skip_verify: true   # only for an https:// upstream with a self-signed certificate
  direct:
    type: direct
```

See the Config shape section in [SALUZI.md](SALUZI.md) for the full `timeouts`, `limits`, and `log` fields. Default limits allow 128 concurrent tunnels, 256 in-flight requests, and a 400-connection burst per IP; if the whole team sits behind one NAT IP, raise the per-IP caps and the matching global caps together. Changing `limits.max_header_bytes` requires a restart.

## Security and limits

What CloakRelay does:

- Real upstream usernames and passwords never appear in proxy responses, logs, `/status`, or the redacted `/config` response.
- The client's `Proxy-Authorization` is stripped before forwarding; in upstream mode only the relay's own credentials are sent.
- Upstream proxy `407` error pages are never relayed to clients; failed `CONNECT` tunnels report only a status code.
- The admin API listens on loopback by default and requires a bearer token on every endpoint except `/healthz`.
- Per-source connection, request, tunnel, and new-connection rates are capped; idle tunnels and stalled uploads/downloads are reaped, and rejection counters appear in `status`.

What you must handle yourself:

- **The config file and `admin_token` are as sensitive as the upstream password.** Anyone who can read them can impersonate or alter the relay. Files are written `0600` on Linux/macOS; on Windows restrict the ACL to administrators and the service account.
- **Prefer an `https://` upstream.** A plaintext `http://` upstream exposes credentials on the relay-to-upstream path and prints a startup warning.
- **A coordinated multi-IP flood needs network-layer protection.** Application limits protect the process and ordinary clients, but do not replace a firewall, ACL, SYN cookies, or port access control.
- Operating-system access and the upstream proxy itself are outside the hiding boundary.

## FAQ

| Symptom | Likely cause and fix |
|---|---|
| Browser keeps prompting for credentials or returns 407 | Wrong shared password or mismatched username. Reissue with `cloakrelay password` |
| Returns 429 `Too Many Requests` | A connection, request, or tunnel limit was hit. Check the rejected counters in `status`; if the team shares one NAT IP, raise the per-IP limits |
| Returns 502 | The upstream proxy is unreachable, rejects auth, or the target is unreachable. Check with `cloakrelay upstream test corp` |
| Connection closes immediately after opening | Connection count or new-connection rate exceeded; inspect `limits` and look for a noisy client |
| `check` reports a config error | Fix the YAML as indicated; listener address changes need a restart |
| Clients time out | Confirm the proxy port is open and `listen` is an intranet address reachable by the team; `listen: 0.0.0.0` binds all interfaces |

## Documentation

| I want to... | Read... |
|---|---|
| Understand request flow, hot reload, and security invariants | [SALUZI.md](SALUZI.md) |
| Inspect credential-leak regression tests | [internal/relay/leak_test.go](internal/relay/leak_test.go) |
| Inspect rate-limit and DoS regression tests | [internal/relay/dos_test.go](internal/relay/dos_test.go) |
| Check default concurrency expectations | [internal/relay/concurrency_test.go](internal/relay/concurrency_test.go) |
| See CLI flags | Run `cloakrelay --help` or use the command table above |

Run all tests with `go test ./...` (Go 1.23+ required). Dependencies are vendored, so the build works offline.

## Contributing and license

Report issues and suggestions through [GitHub Issues](https://github.com/Jialiang6/cloak-relay/issues). Before submitting a change, run `go test ./...` and `go vet ./...`.

This project is released under the [MIT License](LICENSE).
