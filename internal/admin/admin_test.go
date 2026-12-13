package admin_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cloakrelay/internal/admin"
	"cloakrelay/internal/config"
	"cloakrelay/internal/relay"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

func adminConfig(t *testing.T, upstreams map[string]config.Upstream, active string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:29080"
	cfg.AdminListen = "127.0.0.1:29081"
	cfg.AdminToken = "0123456789abcdef0123456789abcdef"
	cfg.Auth = config.Auth{Username: "team", Password: "shared-secret"}
	cfg.Upstreams = upstreams
	cfg.ActiveUpstream = active
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg
}

func newAdmin(t *testing.T, cfg config.Config) (*relay.Manager, *admin.Client, *httptest.Server, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	level := new(slog.LevelVar)
	mgr, err := relay.NewManager(path, cfg, discardLogger(), level, "test")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(mgr.Close)

	srv := admin.NewServer("127.0.0.1:0", mgr, discardLogger())
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	clientCfg := cfg.Clone()
	clientCfg.AdminListen = u.Host
	return mgr, admin.NewClient(clientCfg), ts, path
}

func TestAdminRequiresToken(t *testing.T) {
	cfg := adminConfig(t, map[string]config.Upstream{"direct": {Type: "direct"}}, "direct")
	_, _, ts, _ := newAdmin(t, cfg)

	resp, err := http.Get(ts.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}

	resp, err = http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz = %d, want 200", resp.StatusCode)
	}
}

func TestAdminStatusPasswordAndUpstreams(t *testing.T) {
	cfg := adminConfig(t, map[string]config.Upstream{"direct": {Type: "direct"}}, "direct")
	mgr, client, _, path := newAdmin(t, cfg)
	ctx := context.Background()

	var status relay.Status
	if err := client.Get(ctx, "/status", &status); err != nil {
		t.Fatalf("status: %v", err)
	}
	if status.ActiveUpstream != "direct" {
		t.Fatalf("active = %q", status.ActiveUpstream)
	}

	var out struct {
		OK bool `json:"ok"`
	}
	if err := client.Post(ctx, "/password", map[string]string{"password": "rotated-secret"}, &out); err != nil {
		t.Fatalf("password: %v", err)
	}
	if !out.OK {
		t.Fatal("password response did not report ok")
	}
	if got := mgr.Snapshot().Config.Auth.Password; got != "rotated-secret" {
		t.Fatalf("in-memory password = %q", got)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "rotated-secret") {
		t.Fatal("password was not persisted")
	}

	if err := client.Put(ctx, "/upstreams/backup", map[string]any{"type": "direct"}, &out); err != nil {
		t.Fatalf("put upstream: %v", err)
	}
	var useResp struct {
		Active string `json:"active_upstream"`
	}
	if err := client.Post(ctx, "/use", map[string]string{"name": "backup"}, &useResp); err != nil {
		t.Fatalf("use: %v", err)
	}
	if useResp.Active != "backup" {
		t.Fatalf("active = %q", useResp.Active)
	}
	if got := mgr.Snapshot().ActiveName; got != "backup" {
		t.Fatalf("snapshot active = %q", got)
	}

	if err := client.Delete(ctx, "/upstreams/direct", &out); err != nil {
		t.Fatalf("delete upstream: %v", err)
	}
	if _, ok := mgr.Snapshot().Config.Upstreams["direct"]; ok {
		t.Fatal("direct upstream was not deleted")
	}
	if err := client.Delete(ctx, "/upstreams/backup", &out); err == nil {
		t.Fatal("deleting the active upstream should fail")
	}
}

func TestAdminConfigRedaction(t *testing.T) {
	cfg := adminConfig(t, map[string]config.Upstream{
		"corp":   {Type: "proxy", URL: "http://realuser:realpass@10.0.0.1:3128"},
		"direct": {Type: "direct"},
	}, "corp")
	_, client, _, _ := newAdmin(t, cfg)

	var redacted any
	if err := client.Get(context.Background(), "/config", &redacted); err != nil {
		t.Fatalf("config: %v", err)
	}
	blob, err := json.Marshal(redacted)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"realuser", "realpass", "shared-secret", "0123456789abcdef0123456789abcdef"} {
		if strings.Contains(string(blob), secret) {
			t.Fatalf("config endpoint leaked %q: %s", secret, blob)
		}
	}
	if !strings.Contains(string(blob), "10.0.0.1:3128") {
		t.Fatalf("config endpoint should show the upstream host: %s", blob)
	}
}

func TestAdminUpstreamTest(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer target.Close()
	targetURL, _ := url.Parse(target.URL)

	cfg := adminConfig(t, map[string]config.Upstream{"direct": {Type: "direct"}}, "direct")
	_, client, _, _ := newAdmin(t, cfg)

	var out struct {
		OK        bool   `json:"ok"`
		Upstream  string `json:"upstream"`
		Target    string `json:"target"`
		LatencyMS int64  `json:"latency_ms"`
	}
	body := map[string]any{"target": targetURL.Host, "timeout_seconds": 5}
	if err := client.Post(context.Background(), "/upstreams/direct/test", body, &out); err != nil {
		t.Fatalf("upstream test: %v", err)
	}
	if !out.OK || out.Upstream != "direct" || out.Target != targetURL.Host {
		t.Fatalf("unexpected result: %+v", out)
	}
	if out.LatencyMS < 0 {
		t.Fatalf("latency = %d", out.LatencyMS)
	}
}
