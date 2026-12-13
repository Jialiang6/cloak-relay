package relay_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cloakrelay/internal/config"
	"cloakrelay/internal/relay"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

func testConfig(t *testing.T, upstreams map[string]config.Upstream, active string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:28080"
	cfg.AdminListen = "127.0.0.1:28081"
	cfg.AdminToken = "0123456789abcdef0123456789abcdef"
	cfg.Auth = config.Auth{Username: "team", Password: "shared-secret"}
	cfg.Upstreams = upstreams
	cfg.ActiveUpstream = active
	cfg.Timeouts.Dial = config.Duration(2 * time.Second)
	cfg.Timeouts.Header = config.Duration(5 * time.Second)
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("test config invalid: %v", err)
	}
	return cfg
}

func newRelay(t *testing.T, cfg config.Config) (*relay.Manager, *httptest.Server, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	level := new(slog.LevelVar)
	mgr, err := relay.NewManager(path, cfg, discardLogger(), level, "test")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(mgr.Close)
	srv := httptest.NewServer(relay.NewServer(mgr, discardLogger()))
	t.Cleanup(srv.Close)
	return mgr, srv, path
}

func clientVia(t *testing.T, relayURL, user, pass string) *http.Client {
	t.Helper()
	u, err := url.Parse(relayURL)
	if err != nil {
		t.Fatalf("parse relay URL: %v", err)
	}
	u.User = url.UserPassword(user, pass)
	tr := &http.Transport{
		Proxy:             http.ProxyURL(u),
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives: true,
		ForceAttemptHTTP2: false,
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func directConfig(t *testing.T) config.Config {
	return testConfig(t, map[string]config.Upstream{
		"direct": {Type: "direct"},
	}, "direct")
}

func TestForwardPlainHTTPAndAuth(t *testing.T) {
	var sawProxyAuth string
	var mu sync.Mutex
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sawProxyAuth = r.Header.Get("Proxy-Authorization")
		mu.Unlock()
		io.WriteString(w, "hello from target")
	}))
	defer target.Close()

	_, relaySrv, _ := newRelay(t, directConfig(t))

	good := clientVia(t, relaySrv.URL, "team", "shared-secret")
	resp, err := good.Get(target.URL + "/path?q=1")
	if err != nil {
		t.Fatalf("GET through relay: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hello from target" {
		t.Fatalf("unexpected response: %d %q", resp.StatusCode, body)
	}
	mu.Lock()
	gotAuth := sawProxyAuth
	mu.Unlock()
	if gotAuth != "" {
		t.Fatalf("target saw Proxy-Authorization %q", gotAuth)
	}

	bad := clientVia(t, relaySrv.URL, "team", "wrong")
	resp, err = bad.Get(target.URL)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusProxyAuthRequired {
			t.Fatalf("bad password status = %d, want 407", resp.StatusCode)
		}
	}
}

func TestConnectHTTPS(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := r.Header.Get("Proxy-Authorization"); h != "" {
			t.Errorf("target saw Proxy-Authorization %q", h)
		}
		io.WriteString(w, "secure hello")
	}))
	defer target.Close()

	_, relaySrv, _ := newRelay(t, directConfig(t))
	client := clientVia(t, relaySrv.URL, "team", "shared-secret")
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("HTTPS through relay: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "secure hello" {
		t.Fatalf("unexpected response: %d %q", resp.StatusCode, body)
	}
}

type fakeProxy struct {
	t    *testing.T
	auth string
	seen chan string
	srv  *httptest.Server
}

func newFakeProxy(t *testing.T, user, pass string) *fakeProxy {
	fp := &fakeProxy{
		t:    t,
		auth: "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass)),
		seen: make(chan string, 64),
	}
	fp.srv = httptest.NewServer(http.HandlerFunc(fp.handle))
	t.Cleanup(fp.srv.Close)
	return fp
}

func (fp *fakeProxy) handle(w http.ResponseWriter, r *http.Request) {
	got := r.Header.Get("Proxy-Authorization")
	select {
	case fp.seen <- got:
	default:
	}
	if got != fp.auth {
		w.Header().Set("Proxy-Authenticate", `Basic realm="fake-upstream"`)
		w.WriteHeader(http.StatusProxyAuthRequired)
		return
	}
	if r.Method == http.MethodConnect {
		fp.handleConnect(w, r)
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.Header.Del("Proxy-Authorization")
	out.Header.Del("Proxy-Connection")
	resp, err := (&http.Transport{DisableCompression: true}).RoundTrip(out)
	if err != nil {
		http.Error(w, "502", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, values := range resp.Header {
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

func (fp *fakeProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	upstream, err := net.Dial("tcp", r.Host)
	if err != nil {
		http.Error(w, "502", http.StatusBadGateway)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		upstream.Close()
		http.Error(w, "500", http.StatusInternalServerError)
		return
	}
	client, _, err := hijacker.Hijack()
	if err != nil {
		upstream.Close()
		return
	}
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		client.Close()
		upstream.Close()
		return
	}
	copyBoth(client, upstream)
}

func copyBoth(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		io.Copy(a, b)
		if cw, ok := a.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		io.Copy(b, a)
		if cw, ok := b.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		}
	}()
	wg.Wait()
	a.Close()
	b.Close()
}

func upstreamConfig(t *testing.T, fp *fakeProxy) config.Config {
	u, err := url.Parse(fp.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return testConfig(t, map[string]config.Upstream{
		"corp": {Type: "proxy", URL: "http://realuser:realpass@" + u.Host},
	}, "corp")
}

func TestUpstreamCredentialsAreHiddenAndUsed(t *testing.T) {
	fp := newFakeProxy(t, "realuser", "realpass")
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := r.Header.Get("Proxy-Authorization"); h != "" {
			t.Errorf("target saw Proxy-Authorization %q", h)
		}
		io.WriteString(w, "via upstream")
	}))
	defer target.Close()
	tlsTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "secure via upstream")
	}))
	defer tlsTarget.Close()

	_, relaySrv, _ := newRelay(t, upstreamConfig(t, fp))
	client := clientVia(t, relaySrv.URL, "team", "shared-secret")

	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("plain GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "via upstream" {
		t.Fatalf("plain response: %d %q", resp.StatusCode, body)
	}

	resp, err = client.Get(tlsTarget.URL)
	if err != nil {
		t.Fatalf("HTTPS GET: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "secure via upstream" {
		t.Fatalf("secure response: %d %q", resp.StatusCode, body)
	}

	shared := "Basic " + base64.StdEncoding.EncodeToString([]byte("team:shared-secret"))
	close(fp.seen)
	for got := range fp.seen {
		if strings.Contains(got, "shared-secret") || got == shared {
			t.Fatalf("upstream proxy saw the shared client credentials: %q", got)
		}
		if got != fp.auth {
			t.Fatalf("upstream proxy saw %q, want real credentials", got)
		}
	}
}

func TestHotPasswordRotation(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer target.Close()

	mgr, relaySrv, cfgPath := newRelay(t, directConfig(t))
	oldClient := clientVia(t, relaySrv.URL, "team", "shared-secret")
	if resp, err := oldClient.Get(target.URL); err != nil {
		t.Fatalf("initial GET: %v", err)
	} else {
		resp.Body.Close()
	}

	if err := mgr.UpdatePassword("new-secret"); err != nil {
		t.Fatalf("UpdatePassword: %v", err)
	}

	resp, err := oldClient.Get(target.URL)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusProxyAuthRequired {
			t.Fatalf("old password status = %d, want 407", resp.StatusCode)
		}
	}

	newClient := clientVia(t, relaySrv.URL, "team", "new-secret")
	resp, err = newClient.Get(target.URL)
	if err != nil {
		t.Fatalf("GET with new password: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("new password status = %d", resp.StatusCode)
	}

	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !strings.Contains(string(data), "new-secret") {
		t.Fatal("new password was not persisted to the config file")
	}
}

func TestHotUpstreamSwitch(t *testing.T) {
	fp := newFakeProxy(t, "realuser", "realpass")
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "live")
	}))
	defer target.Close()

	u, _ := url.Parse(fp.srv.URL)
	cfg := testConfig(t, map[string]config.Upstream{
		"dead": {Type: "proxy", URL: "http://127.0.0.1:1"},
		"live": {Type: "proxy", URL: "http://realuser:realpass@" + u.Host},
	}, "dead")
	mgr, relaySrv, cfgPath := newRelay(t, cfg)
	client := clientVia(t, relaySrv.URL, "team", "shared-secret")

	resp, err := client.Get(target.URL)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("dead upstream status = %d, want 502", resp.StatusCode)
		}
	}

	if err := mgr.UseUpstream("live"); err != nil {
		t.Fatalf("UseUpstream: %v", err)
	}
	resp, err = client.Get(target.URL)
	if err != nil {
		t.Fatalf("GET after switch: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "live" {
		t.Fatalf("after switch: %d %q", resp.StatusCode, body)
	}

	data, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(data), "active_upstream: live") {
		t.Fatalf("config did not persist the switch:\n%s", data)
	}
}

func TestUpgradeTunnel(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "echo") {
			http.Error(w, "expected upgrade", http.StatusBadRequest)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		rw.Flush()
		scanner := bufio.NewScanner(rw)
		for scanner.Scan() {
			fmt.Fprintf(rw, "echo:%s\n", scanner.Text())
			rw.Flush()
		}
	}))
	defer target.Close()

	_, relaySrv, _ := newRelay(t, directConfig(t))
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")
	conn, err := net.Dial("tcp", relayAddr)
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	targetURL, _ := url.Parse(target.URL)
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("team:shared-secret"))
	fmt.Fprintf(conn, "GET %s/ HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n",
		target.URL, targetURL.Host, auth)

	br := bufio.NewReader(conn)
	req, _ := http.NewRequest("GET", target.URL, nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	if _, err := io.WriteString(conn, "ping\n"); err != nil {
		t.Fatalf("write tunnel data: %v", err)
	}
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read tunnel echo: %v", err)
	}
	if line != "echo:ping\n" {
		t.Fatalf("echo = %q", line)
	}
}

func TestStatusAndRedactedConfigDoNotLeakSecrets(t *testing.T) {
	fp := newFakeProxy(t, "realuser", "realpass")
	mgr, _, _ := newRelay(t, upstreamConfig(t, fp))

	statusJSON, err := json.Marshal(mgr.Status())
	if err != nil {
		t.Fatal(err)
	}
	configJSON, err := json.Marshal(mgr.RedactedConfig())
	if err != nil {
		t.Fatal(err)
	}
	for _, blob := range []string{string(statusJSON), string(configJSON)} {
		for _, secret := range []string{"realuser", "realpass", "shared-secret", "0123456789abcdef0123456789abcdef"} {
			if strings.Contains(blob, secret) {
				t.Fatalf("admin output leaked %q: %s", secret, blob)
			}
		}
	}
	if !strings.Contains(string(statusJSON), "http://") {
		t.Fatalf("status should still show the upstream host: %s", statusJSON)
	}
}

func TestReloadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	initial := directConfig(t)
	data, err := config.Marshal(initial)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	level := new(slog.LevelVar)
	mgr, err := relay.NewManager(path, *loaded, discardLogger(), level, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)

	if got := mgr.Snapshot().ActiveName; got != "direct" {
		t.Fatalf("active = %q", got)
	}
	gen := mgr.Snapshot().Gen

	// Invalid edit is rejected and the old runtime keeps serving.
	bad := strings.Replace(string(data), "password: shared-secret", `password: ""`, 1)
	if bad == string(data) {
		t.Fatalf("test setup: could not rewrite password field:\n%s", data)
	}
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReloadFile(); err == nil {
		t.Fatal("expected invalid reload to fail")
	}
	if mgr.Snapshot().Gen != gen {
		t.Fatal("generation changed after rejected reload")
	}

	// Valid edit switches upstream.
	next := initial.Clone()
	next.Upstreams["corp"] = config.Upstream{Type: "proxy", URL: "http://127.0.0.1:3128"}
	next.ActiveUpstream = "corp"
	next.Normalize()
	nextData, err := config.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nextData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReloadFile(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := mgr.Snapshot().ActiveName; got != "corp" {
		t.Fatalf("active after reload = %q", got)
	}
	newGen := mgr.Snapshot().Gen
	if newGen == gen {
		t.Fatal("generation did not advance")
	}

	// Unchanged file is skipped.
	if err := mgr.ReloadFile(); err != nil {
		t.Fatalf("second reload: %v", err)
	}
	if mgr.Snapshot().Gen != newGen {
		t.Fatal("unchanged file caused a reload")
	}
}

func TestNormalizeConnectTargetRejectsInjection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := relay.TestEndpoint(ctx, config.Endpoint{Scheme: "direct"}, "example.com:443\r\nX-Evil: 1", time.Second)
	if err == nil {
		t.Fatal("expected injection target to be rejected")
	}
}
