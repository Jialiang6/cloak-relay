package relay_test

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloakrelay/internal/admin"
	"cloakrelay/internal/config"
	"cloakrelay/internal/relay"
)

const (
	sharedUser     = "team"
	sharedPassword = "shared-secret"
	realUser       = "realuser"
	realPassword   = "realpass"
)

func sharedBasic() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(sharedUser+":"+sharedPassword))
}

func realBasic() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(realUser+":"+realPassword))
}

func proxyHost(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}

func rawProxyRequest(t *testing.T, relayAddr, raw string, req *http.Request) (*http.Response, string, error) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", relayAddr, 3*time.Second)
	if err != nil {
		return nil, "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, raw); err != nil {
		return nil, "", err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	return resp, string(body), nil
}

// The target must never be able to observe the upstream credentials, even when
// the client forges proxy headers and tries several methods.
func TestLeakTargetNeverSeesUpstreamCredentials(t *testing.T) {
	fp := newFakeProxy(t, realUser, realPassword)
	var (
		mu   sync.Mutex
		seen []http.Header
	)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	defer target.Close()

	_, relaySrv, _ := newRelay(t, upstreamConfig(t, fp))
	client := clientVia(t, relaySrv.URL, sharedUser, sharedPassword)

	for _, method := range []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "TRACE"} {
		var body io.Reader
		if method == "POST" || method == "PUT" || method == "PATCH" {
			body = strings.NewReader("payload")
		}
		req, err := http.NewRequest(method, target.URL+"/echo", body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Proxy-Authorization", sharedBasic())
		req.Header.Set("Connection", "Proxy-Authorization, close")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s through relay: %v", method, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d", method, resp.StatusCode)
		}
	}

	mu.Lock()
	for i, h := range seen {
		if got := h.Get("Proxy-Authorization"); got != "" {
			t.Errorf("request %d: target saw Proxy-Authorization %q", i, got)
		}
		if got := h.Get("Proxy-Connection"); got != "" {
			t.Errorf("request %d: target saw Proxy-Connection %q", i, got)
		}
	}
	mu.Unlock()

	close(fp.seen)
	for got := range fp.seen {
		if got == sharedBasic() || strings.Contains(got, sharedPassword) {
			t.Fatalf("upstream saw the shared client credentials: %q", got)
		}
		if got != realBasic() {
			t.Fatalf("upstream saw %q, want the real credentials", got)
		}
	}
}

// A misbehaving upstream proxy that echoes its own account in a 407 must not
// be able to pass that through to the client.
func TestLeakUpstream407BodyNotForwarded(t *testing.T) {
	leak := realUser + ":" + realPassword
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Proxy-Authenticate", `Basic realm="`+leak+`"`)
		w.Header().Set("X-Upstream-Leak", leak)
		w.WriteHeader(http.StatusProxyAuthRequired)
		_, _ = io.WriteString(w, "upstream body "+leak)
	}))
	defer upstream.Close()

	cfg := testConfig(t, map[string]config.Upstream{
		"corp": {Type: "proxy", URL: "http://" + realUser + ":" + realPassword + "@" + proxyHost(t, upstream)},
	}, "corp")
	_, relaySrv, _ := newRelay(t, cfg)
	client := clientVia(t, relaySrv.URL, sharedUser, sharedPassword)

	resp, err := client.Get("http://127.0.0.1:1/anything")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Upstream-Leak"); got != "" {
		t.Fatalf("client received upstream header %q", got)
	}
	for _, secret := range []string{realUser, realPassword} {
		if strings.Contains(string(body), secret) {
			t.Fatalf("client body leaked %q: %q", secret, body)
		}
	}
}

func newRelayWithLogger(t *testing.T, cfg config.Config, logger *slog.Logger) (*relay.Manager, *httptest.Server) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	mgr, err := relay.NewManager(path, cfg, logger, new(slog.LevelVar), "test")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(mgr.Close)
	srv := httptest.NewServer(relay.NewServer(mgr, logger))
	t.Cleanup(srv.Close)
	return mgr, srv
}

// A CONNECT failure at the upstream must produce an opaque 502, not the
// upstream's error page, and must not copy that page into the relay log.
func TestLeakConnectFailureDoesNotEchoUpstreamBody(t *testing.T) {
	leak := realUser + ":" + realPassword
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream-Leak", leak)
		w.WriteHeader(http.StatusProxyAuthRequired)
		_, _ = io.WriteString(w, "upstream body "+leak)
	}))
	defer upstream.Close()

	cfg := testConfig(t, map[string]config.Upstream{
		"corp": {Type: "proxy", URL: "http://" + realUser + ":" + realPassword + "@" + proxyHost(t, upstream)},
	}, "corp")
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	_, relaySrv := newRelayWithLogger(t, cfg, logger)
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")

	raw := fmt.Sprintf("CONNECT 127.0.0.1:443 HTTP/1.1\r\nHost: 127.0.0.1:443\r\nProxy-Authorization: %s\r\n\r\n", sharedBasic())
	req := &http.Request{Method: "CONNECT", URL: &url.URL{Host: "127.0.0.1:443"}, Host: "127.0.0.1:443"}
	resp, body, err := rawProxyRequest(t, relayAddr, raw, req)
	if err != nil {
		t.Fatalf("CONNECT: %v", err)
	}
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Upstream-Leak"); got != "" {
		t.Fatalf("client received upstream header %q", got)
	}
	for _, secret := range []string{realUser, realPassword} {
		if strings.Contains(body, secret) {
			t.Fatalf("CONNECT response leaked %q: %q", secret, body)
		}
	}

	// The upstream response body must not be retained in the error/log path
	// either. This assertion fails if connectThrough starts wrapping the body.
	logged := logBuf.String()
	for _, needle := range []string{realUser, realPassword, "upstream body"} {
		if strings.Contains(logged, needle) {
			t.Fatalf("CONNECT failure log leaked %q:\n%s", needle, logged)
		}
	}
}

// Even if a team member reaches the loopback admin API through the proxy, the
// token is required and the responses stay redacted.
func TestLeakAdminAPIThroughProxyRequiresToken(t *testing.T) {
	fp := newFakeProxy(t, realUser, realPassword)
	cfg := upstreamConfig(t, fp)
	mgr, relaySrv, _ := newRelay(t, cfg)

	admSrv := admin.NewServer("127.0.0.1:0", mgr, discardLogger())
	admTS := httptest.NewServer(admSrv.Handler())
	defer admTS.Close()

	client := clientVia(t, relaySrv.URL, sharedUser, sharedPassword)
	get := func(path, token string) (*http.Response, string) {
		req, err := http.NewRequest(http.MethodGet, admTS.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp, string(body)
	}

	resp, body := get("/status", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token status = %d, want 401", resp.StatusCode)
	}
	for _, secret := range []string{realUser, realPassword, sharedPassword, cfg.AdminToken} {
		if strings.Contains(body, secret) {
			t.Fatalf("unauthenticated admin response leaked %q", secret)
		}
	}

	resp, _ = get("/status", "wrong-token")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", resp.StatusCode)
	}

	resp, body = get("/healthz", "")
	if resp.StatusCode != http.StatusOK || strings.Contains(body, realUser) || strings.Contains(body, realPassword) {
		t.Fatalf("healthz status = %d body = %q", resp.StatusCode, body)
	}

	resp, body = get("/config", cfg.AdminToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorized config status = %d", resp.StatusCode)
	}
	for _, secret := range []string{realUser, realPassword, sharedPassword, cfg.AdminToken} {
		if strings.Contains(body, secret) {
			t.Fatalf("authorized redacted config leaked %q: %s", secret, body)
		}
	}
	if !strings.Contains(body, "127.0.0.1") {
		t.Fatalf("redacted config should still show the upstream host: %s", body)
	}
}

type authSignature struct {
	status    int
	challenge string
	ctype     string
	body      string
}

// Wrong username, wrong password, malformed and missing auth must be
// indistinguishable so the team cannot probe the shared account.
func TestLeakAuthResponsesAreIndistinguishable(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "should not reach")
	}))
	defer target.Close()

	_, relaySrv, _ := newRelay(t, directConfig(t))
	base, err := url.Parse(relaySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	clientWith := func(user *url.Userinfo) *http.Client {
		u := *base
		u.User = user
		tr := &http.Transport{Proxy: http.ProxyURL(&u), DisableKeepAlives: true}
		t.Cleanup(tr.CloseIdleConnections)
		return &http.Client{Transport: tr, Timeout: 5 * time.Second}
	}
	probe := func(c *http.Client, header string) authSignature {
		req, err := http.NewRequest(http.MethodGet, target.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if header != "" {
			req.Header.Set("Proxy-Authorization", header)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("probe: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return authSignature{
			status:    resp.StatusCode,
			challenge: resp.Header.Get("Proxy-Authenticate"),
			ctype:     resp.Header.Get("Content-Type"),
			body:      string(body),
		}
	}

	sigs := []authSignature{
		probe(clientWith(nil), ""),
		probe(clientWith(nil), "Basic !!!not-base64!!!"),
		probe(clientWith(url.UserPassword("other", sharedPassword)), ""),
		probe(clientWith(url.UserPassword(sharedUser, "wrong")), ""),
	}
	for i, sig := range sigs {
		if sig.status != http.StatusProxyAuthRequired {
			t.Fatalf("probe %d status = %d", i, sig.status)
		}
		if sig != sigs[0] {
			t.Fatalf("probe %d differs from probe 0:\n%+v\n%+v", i, sigs[0], sig)
		}
	}
}

// CONNECT targets that smuggle URI/authority syntax must be rejected before
// any upstream proxy is contacted.
func TestLeakConnectTargetInjectionRejected(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer upstream.Close()

	cfg := testConfig(t, map[string]config.Upstream{
		"corp": {Type: "proxy", URL: "http://" + realUser + ":" + realPassword + "@" + proxyHost(t, upstream)},
	}, "corp")
	_, relaySrv, _ := newRelay(t, cfg)
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")

	badTargets := []string{
		"evil@127.0.0.1:443",
		"127.0.0.1/evil:443",
		"127.0.0.1?x:443",
		"127.0.0.1#x:443",
		"127.0.0.1:0",
		"127.0.0.1:99999",
		":443",
	}
	for _, target := range badTargets {
		raw := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", target, target, sharedBasic())
		req := &http.Request{Method: "CONNECT", URL: &url.URL{Host: target}, Host: target}
		resp, _, err := rawProxyRequest(t, relayAddr, raw, req)
		if err == nil && resp.StatusCode != http.StatusBadRequest {
			t.Errorf("target %q status = %d, want 400", target, resp.StatusCode)
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("target %q reached the upstream proxy (%d hits)", target, got)
		}
	}

	// Control: a valid target does reach the upstream, proving the setup is live.
	raw := fmt.Sprintf("CONNECT 127.0.0.1:443 HTTP/1.1\r\nHost: 127.0.0.1:443\r\nProxy-Authorization: %s\r\n\r\n", sharedBasic())
	req := &http.Request{Method: "CONNECT", URL: &url.URL{Host: "127.0.0.1:443"}, Host: "127.0.0.1:443"}
	resp, _, err := rawProxyRequest(t, relayAddr, raw, req)
	if err != nil {
		t.Fatalf("control CONNECT: %v", err)
	}
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("control status = %d, want 502", resp.StatusCode)
	}
	if hits.Load() == 0 {
		t.Fatal("control CONNECT did not reach the upstream proxy")
	}
}

// Only plain HTTP and CONNECT are proxied; file:// and ftp:// must never reach
// a local file or a foreign protocol handler.
func TestLeakNonHTTPSchemesRejected(t *testing.T) {
	_, relaySrv, _ := newRelay(t, directConfig(t))
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")

	reqs := []string{
		fmt.Sprintf("GET file:///etc/passwd HTTP/1.1\r\nHost: x\r\nProxy-Authorization: %s\r\n\r\n", sharedBasic()),
		fmt.Sprintf("GET ftp://example.com/etc/passwd HTTP/1.1\r\nHost: example.com\r\nProxy-Authorization: %s\r\n\r\n", sharedBasic()),
	}
	for _, raw := range reqs {
		resp, body, err := rawProxyRequest(t, relayAddr, raw, &http.Request{Method: http.MethodGet})
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (body %q)", resp.StatusCode, body)
		}
		if strings.Contains(body, "root:") {
			t.Fatalf("local file content leaked: %q", body)
		}
	}
}

func newFakeProxyTLS(t *testing.T, user, pass string) *fakeProxy {
	t.Helper()
	fp := &fakeProxy{
		t:    t,
		auth: "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass)),
		seen: make(chan string, 64),
	}
	fp.srv = httptest.NewTLSServer(http.HandlerFunc(fp.handle))
	t.Cleanup(fp.srv.Close)
	return fp
}

// Credentials sent to an https:// upstream are protected by TLS. The target
// still never sees them.
func TestLeakHTTPSUpstreamProtectsCredentials(t *testing.T) {
	fp := newFakeProxyTLS(t, realUser, realPassword)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Proxy-Authorization"); got != "" {
			t.Errorf("target saw Proxy-Authorization %q", got)
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer target.Close()

	cfg := testConfig(t, map[string]config.Upstream{
		"corp": {Type: "proxy", URL: "https://" + realUser + ":" + realPassword + "@" + proxyHost(t, fp.srv), SkipVerify: true},
	}, "corp")
	_, relaySrv, _ := newRelay(t, cfg)
	client := clientVia(t, relaySrv.URL, sharedUser, sharedPassword)

	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("GET through TLS upstream: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	close(fp.seen)
	for got := range fp.seen {
		if got != fp.auth {
			t.Fatalf("TLS upstream saw %q, want the real credentials", got)
		}
	}
}

// Without skip_verify, a self-signed upstream is rejected before any request
// (and therefore any credential) is sent.
func TestLeakHTTPSUpstreamVerificationEnforced(t *testing.T) {
	fp := newFakeProxyTLS(t, realUser, realPassword)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer target.Close()

	cfg := testConfig(t, map[string]config.Upstream{
		"corp": {Type: "proxy", URL: "https://" + realUser + ":" + realPassword + "@" + proxyHost(t, fp.srv), SkipVerify: false},
	}, "corp")
	_, relaySrv, _ := newRelay(t, cfg)
	client := clientVia(t, relaySrv.URL, sharedUser, sharedPassword)

	resp, err := client.Get(target.URL)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", resp.StatusCode)
		}
	}
	select {
	case got := <-fp.seen:
		t.Fatalf("upstream saw credentials despite certificate verification failure: %q", got)
	default:
	}
}

// Logs must contain neither the upstream account nor the shared client secret.
func TestLeakLogsDoNotContainCredentials(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusProxyAuthRequired)
		_, _ = io.WriteString(w, "upstream body "+realUser+":"+realPassword)
	}))
	defer upstream.Close()

	cfg := testConfig(t, map[string]config.Upstream{
		"corp": {Type: "proxy", URL: "http://" + realUser + ":" + realPassword + "@" + proxyHost(t, upstream)},
	}, "corp")
	path := filepath.Join(t.TempDir(), "config.yaml")
	level := new(slog.LevelVar)
	mgr, err := relay.NewManager(path, cfg, logger, level, "test")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(mgr.Close)
	srv := httptest.NewServer(relay.NewServer(mgr, logger))
	t.Cleanup(srv.Close)

	good := clientVia(t, srv.URL, sharedUser, sharedPassword)
	if resp, err := good.Get("http://127.0.0.1:1/"); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	// Fail authentication while sending a header that contains the real creds;
	// neither the header nor its value may appear in the log.
	noUser, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{Proxy: http.ProxyURL(noUser), DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	badClient := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:1/", nil)
	req.Header.Set("Proxy-Authorization", realBasic())
	if resp, err := badClient.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	out := logBuf.String()
	for _, secret := range []string{realUser, realPassword, sharedPassword, cfg.AdminToken} {
		if strings.Contains(out, secret) {
			t.Fatalf("logs leaked %q:\n%s", secret, out)
		}
	}
}
