package config

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const validYAML = `
listen: "127.0.0.1:18080"
admin_listen: "127.0.0.1:18081"
admin_token: "0123456789abcdef0123456789abcdef"
auth:
  username: "team"
  password: "shared-secret"
active_upstream: "corp"
upstreams:
  corp:
    type: proxy
    url: "http://realuser:realpass@10.0.0.1:3128"
  direct:
    type: direct
timeouts:
  dial: "5s"
  header: "10s"
  idle: "60s"
log:
  level: "info"
`

func TestParseValid(t *testing.T) {
	cfg, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Listen != "127.0.0.1:18080" {
		t.Fatalf("listen = %q", cfg.Listen)
	}
	if cfg.ActiveUpstream != "corp" {
		t.Fatalf("active = %q", cfg.ActiveUpstream)
	}
	if got := cfg.Timeouts.Dial.Value().String(); got != "5s" {
		t.Fatalf("dial timeout = %s", got)
	}
	ep, err := cfg.ActiveEndpoint()
	if err != nil {
		t.Fatalf("ActiveEndpoint: %v", err)
	}
	if ep.Scheme != "http" || ep.Host != "10.0.0.1:3128" {
		t.Fatalf("endpoint = %+v", ep)
	}
	if !ep.HasAuth() || ep.Username != "realuser" || ep.Password != "realpass" {
		t.Fatalf("endpoint credentials = %+v", ep)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("realuser:realpass"))
	if ep.BasicAuth() != want {
		t.Fatalf("BasicAuth = %q", ep.BasicAuth())
	}
}

func TestParseUnknownField(t *testing.T) {
	_, err := Parse([]byte(validYAML + "\nbogus_field: true\n"))
	if err == nil || !strings.Contains(err.Error(), "bogus_field") {
		t.Fatalf("expected unknown field error, got %v", err)
	}
}

func TestParseEmpty(t *testing.T) {
	if _, err := Parse(nil); err == nil {
		t.Fatal("expected empty config error")
	}
}

func TestValidateMissingPassword(t *testing.T) {
	_, err := Parse([]byte(strings.Replace(validYAML, `password: "shared-secret"`, `password: ""`, 1)))
	if err == nil || !strings.Contains(err.Error(), "auth.password") {
		t.Fatalf("expected password error, got %v", err)
	}
}

func TestValidateActiveUpstreamMissing(t *testing.T) {
	_, err := Parse([]byte(strings.Replace(validYAML, `active_upstream: "corp"`, `active_upstream: "nope"`, 1)))
	if err == nil || !strings.Contains(err.Error(), "active_upstream") {
		t.Fatalf("expected active upstream error, got %v", err)
	}
}

func TestValidateAdminRemoteRequiresOptIn(t *testing.T) {
	remote := strings.Replace(validYAML, `admin_listen: "127.0.0.1:18081"`, `admin_listen: "0.0.0.0:18081"`, 1)
	if _, err := Parse([]byte(remote)); err == nil || !strings.Contains(err.Error(), "admin_allow_remote") {
		t.Fatalf("expected admin_allow_remote error, got %v", err)
	}
	allowed := strings.Replace(remote, `admin_token:`, "admin_allow_remote: true\nadmin_token:", 1)
	if _, err := Parse([]byte(allowed)); err != nil {
		t.Fatalf("expected remote admin to be allowed: %v", err)
	}
}

func TestValidateBadDuration(t *testing.T) {
	_, err := Parse([]byte(strings.Replace(validYAML, `dial: "5s"`, `dial: "soon"`, 1)))
	if err == nil || !strings.Contains(err.Error(), "duration") {
		t.Fatalf("expected duration error, got %v", err)
	}
}

func TestEndpointAddressForm(t *testing.T) {
	up := Upstream{Type: "proxy", Address: "proxy.local:3128", Username: "u", Password: "p"}
	ep, err := up.Endpoint()
	if err != nil {
		t.Fatalf("Endpoint: %v", err)
	}
	if ep.Host != "proxy.local:3128" || !ep.HasAuth() {
		t.Fatalf("endpoint = %+v", ep)
	}
	if _, err := (Upstream{Type: "proxy", Address: "proxy.local"}).Endpoint(); err != nil {
		t.Fatalf("default port should be accepted: %v", err)
	}
	if _, err := (Upstream{Type: "proxy", URL: "http://u:p@h:1", Address: "h:2"}).Endpoint(); err == nil {
		t.Fatal("expected ambiguous config error")
	}
	if _, err := (Upstream{Type: "direct", Address: "h:1"}).Endpoint(); err == nil {
		t.Fatal("expected direct upstream error")
	}
	if _, err := (Upstream{Type: "proxy", URL: "http://h:1/not-allowed"}).Endpoint(); err == nil {
		t.Fatal("expected upstream URL with a path to be rejected")
	}
}

func TestRedactionDoesNotLeakSecrets(t *testing.T) {
	cfg, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	data, err := json.Marshal(cfg.Redacted())
	if err != nil {
		t.Fatalf("marshal redacted: %v", err)
	}
	out := string(data)
	for _, secret := range []string{"realuser", "realpass", "shared-secret", "0123456789abcdef0123456789abcdef"} {
		if strings.Contains(out, secret) {
			t.Fatalf("redacted config leaked %q: %s", secret, out)
		}
	}
	if !strings.Contains(out, "10.0.0.1:3128") {
		t.Fatalf("redacted config should keep the endpoint host: %s", out)
	}
}

func TestMarshalRoundTrip(t *testing.T) {
	cfg, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	data, err := Marshal(*cfg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	again, err := Parse(data)
	if err != nil {
		t.Fatalf("reparse: %v\n%s", err, data)
	}
	if again.ActiveUpstream != cfg.ActiveUpstream || again.Auth.Password != cfg.Auth.Password {
		t.Fatalf("round trip mismatch: %+v vs %+v", again, cfg)
	}
}

func TestWriteAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "config.yaml")
	data, err := Marshal(mustParse(t, validYAML))
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if err := WriteAtomic(path, data); err != nil {
		t.Fatalf("WriteAtomic: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != string(data) {
		t.Fatal("written content differs")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("mode = %o, want 600", perm)
		}
	}
}

func TestLimitsDefaults(t *testing.T) {
	cfg := mustParse(t, validYAML)
	if cfg.Limits.MaxConnections != DefaultMaxConnections {
		t.Fatalf("max_connections = %d", cfg.Limits.MaxConnections)
	}
	if cfg.Limits.MaxRequestsPerIP != DefaultMaxRequestsPerIP {
		t.Fatalf("max_requests_per_ip = %d", cfg.Limits.MaxRequestsPerIP)
	}
	if cfg.Limits.IdleTunnelTimeout.Value() != DefaultIdleTunnelTimeout {
		t.Fatalf("idle_tunnel_timeout = %s", cfg.Limits.IdleTunnelTimeout.Value())
	}
	if cfg.Limits.MaxHeaderBytes != DefaultMaxHeaderBytes {
		t.Fatalf("max_header_bytes = %d", cfg.Limits.MaxHeaderBytes)
	}
	if cfg.Limits.MaxRequestsPerSecondPerIP != DefaultMaxReqPerSecondPerIP {
		t.Fatalf("max_requests_per_second_per_ip = %d", cfg.Limits.MaxRequestsPerSecondPerIP)
	}
	if cfg.Limits.MaxConnectionsPerSecondPerIP != DefaultMaxConnPerSecondPerIP {
		t.Fatalf("max_connections_per_second_per_ip = %d", cfg.Limits.MaxConnectionsPerSecondPerIP)
	}
}

func TestLimitsValidation(t *testing.T) {
	tunnels := strings.Replace(validYAML, "timeouts:",
		"limits:\n  max_requests: 10\n  max_tunnels: 11\ntimeouts:", 1)
	if _, err := Parse([]byte(tunnels)); err == nil || !strings.Contains(err.Error(), "max_tunnels") {
		t.Fatalf("expected tunnel/request consistency error, got %v", err)
	}

	headers := strings.Replace(validYAML, "timeouts:",
		"limits:\n  max_header_bytes: 100\ntimeouts:", 1)
	if _, err := Parse([]byte(headers)); err == nil || !strings.Contains(err.Error(), "max_header_bytes") {
		t.Fatalf("expected max_header_bytes error, got %v", err)
	}
}

func TestWarningsForPlaintextUpstreamCredentials(t *testing.T) {
	cfg := mustParse(t, validYAML)
	warnings := strings.Join(cfg.Warnings(), "\n")
	if !strings.Contains(warnings, "plaintext HTTP") {
		t.Fatalf("expected a plaintext-upstream warning, got: %s", warnings)
	}
}

func TestParseErrorDoesNotLeakURLCredentials(t *testing.T) {
	y := strings.Replace(validYAML,
		`url: "http://realuser:realpass@10.0.0.1:3128"`,
		`url: "http://realuser:realpass@[::1"`, 1)
	if y == validYAML {
		t.Fatal("test setup: failed to replace URL")
	}
	_, err := Parse([]byte(y))
	if err == nil {
		t.Fatal("expected malformed URL to be rejected")
	}
	if strings.Contains(err.Error(), "realuser") || strings.Contains(err.Error(), "realpass") {
		t.Fatalf("parse error leaked credentials: %v", err)
	}
}

func mustParse(t *testing.T, y string) Config {
	t.Helper()
	cfg, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return *cfg
}
