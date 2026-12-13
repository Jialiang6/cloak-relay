package relay_test

import (
	"bufio"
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
	"testing"
	"time"

	"cloakrelay/internal/config"
	"cloakrelay/internal/relay"
)

func waitFor(t *testing.T, what string, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func limitedConfig(t *testing.T, mutate func(*config.Config)) config.Config {
	t.Helper()
	cfg := directConfig(t)
	mutate(&cfg)
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg
}

type openTunnel struct {
	conn net.Conn
	br   *bufio.Reader
}

func openConnect(t *testing.T, relayAddr, target string) (*openTunnel, int, string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", relayAddr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
		target, target, sharedBasic())
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Host: target}, Host: target}
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		t.Fatalf("read CONNECT response: %v", err)
	}
	if resp.StatusCode == http.StatusOK {
		_ = conn.SetReadDeadline(time.Time{})
		return &openTunnel{conn: conn, br: br}, resp.StatusCode, ""
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	conn.Close()
	return nil, resp.StatusCode, string(body)
}

func startHoldTarget(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(io.Discard, c)
				_ = c.Close()
			}()
		}
	}()
	return ln.Addr().String()
}

func TestDoSConcurrentRequestLimit(t *testing.T) {
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		_, _ = io.WriteString(w, "ok")
	}))
	defer target.Close()

	cfg := limitedConfig(t, func(c *config.Config) {
		c.Limits.MaxRequests = 2
		c.Limits.MaxRequestsPerIP = 10
		c.Limits.MaxTunnels = 2
		c.Limits.MaxTunnelsPerIP = 2
	})
	mgr, relaySrv, _ := newRelay(t, cfg)
	client := clientVia(t, relaySrv.URL, sharedUser, sharedPassword)

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get(target.URL)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("slow requests did not reach the target")
		}
	}

	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("third request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("third request status = %d, want 429", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("429 response is missing Retry-After")
	}
	if mgr.Stats().RejectedRequests.Load() < 1 {
		t.Fatal("request rejection was not counted")
	}

	close(release)
	wg.Wait()
	waitFor(t, "request slots released", 2*time.Second, func() bool {
		return mgr.Stats().ActiveRequests.Load() == 0
	})

	resp, err = client.Get(target.URL)
	if err != nil {
		t.Fatalf("recovery request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("recovery status = %d, want 200", resp.StatusCode)
	}
}

func TestDoSRequestLimitPerIP(t *testing.T) {
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		_, _ = io.WriteString(w, "ok")
	}))
	defer target.Close()

	cfg := limitedConfig(t, func(c *config.Config) {
		c.Limits.MaxRequests = 10
		c.Limits.MaxRequestsPerIP = 1
		c.Limits.MaxTunnels = 10
		c.Limits.MaxTunnelsPerIP = 1
	})
	mgr, relaySrv, _ := newRelay(t, cfg)
	client := clientVia(t, relaySrv.URL, sharedUser, sharedPassword)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp, err := client.Get(target.URL)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("slow request did not reach the target")
	}

	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("second request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second request status = %d, want 429 from the per-IP limit", resp.StatusCode)
	}

	close(release)
	wg.Wait()
	waitFor(t, "per-IP request slot released", 2*time.Second, func() bool {
		return mgr.Stats().ActiveRequests.Load() == 0
	})
}

func TestDoSConcurrentTunnelLimit(t *testing.T) {
	targetAddr := startHoldTarget(t)

	cfg := limitedConfig(t, func(c *config.Config) {
		c.Limits.MaxTunnels = 1
		c.Limits.MaxTunnelsPerIP = 10
		c.Limits.MaxRequests = 10
		c.Limits.MaxRequestsPerIP = 10
	})
	mgr, relaySrv, _ := newRelay(t, cfg)
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")

	first, code, _ := openConnect(t, relayAddr, targetAddr)
	if code != http.StatusOK {
		t.Fatalf("first CONNECT status = %d", code)
	}

	_, code, body := openConnect(t, relayAddr, targetAddr)
	if code != http.StatusTooManyRequests {
		t.Fatalf("second CONNECT status = %d, body = %q", code, body)
	}
	if mgr.Stats().RejectedTunnels.Load() < 1 {
		t.Fatal("tunnel rejection was not counted")
	}

	first.conn.Close()
	waitFor(t, "tunnel slot released", 2*time.Second, func() bool {
		return mgr.Stats().ActiveTunnels.Load() == 0
	})

	third, code, _ := openConnect(t, relayAddr, targetAddr)
	if code != http.StatusOK {
		t.Fatalf("third CONNECT status = %d", code)
	}
	third.conn.Close()
	waitFor(t, "tunnels released", 2*time.Second, func() bool {
		return mgr.Stats().ActiveTunnels.Load() == 0
	})
}

func TestDoSIdleTunnelIsClosed(t *testing.T) {
	targetAddr := startHoldTarget(t)

	cfg := limitedConfig(t, func(c *config.Config) {
		c.Limits.IdleTunnelTimeout = config.Duration(300 * time.Millisecond)
		c.Limits.MaxTunnels = 10
		c.Limits.MaxTunnelsPerIP = 10
		c.Limits.MaxRequests = 20
		c.Limits.MaxRequestsPerIP = 20
	})
	mgr, relaySrv, _ := newRelay(t, cfg)
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")

	tc, code, _ := openConnect(t, relayAddr, targetAddr)
	if code != http.StatusOK {
		t.Fatalf("CONNECT status = %d", code)
	}
	_ = tc.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	start := time.Now()
	_, err := tc.br.Read(make([]byte, 1))
	if err == nil {
		t.Fatal("idle tunnel stayed open")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("idle tunnel took %s to close", elapsed)
	}
	tc.conn.Close()
	waitFor(t, "idle tunnel released", 2*time.Second, func() bool {
		return mgr.Stats().ActiveTunnels.Load() == 0
	})
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func TestDoSSlowUploadReleased(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "ok")
	}))
	defer target.Close()

	cfg := limitedConfig(t, func(c *config.Config) {
		c.Limits.RequestIdleTimeout = config.Duration(300 * time.Millisecond)
		c.Limits.MaxRequests = 10
		c.Limits.MaxRequestsPerIP = 10
		c.Limits.MaxTunnels = 10
		c.Limits.MaxTunnelsPerIP = 10
	})
	mgr, relaySrv, _ := newRelay(t, cfg)
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")
	targetURL, _ := url.Parse(target.URL)

	conn, err := net.Dial("tcp", relayAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "POST %s/ HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n"+
		"Content-Length: 1000000\r\nConnection: close\r\n\r\n",
		target.URL, targetURL.Host, sharedBasic())
	if _, err := conn.Write([]byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	start := time.Now()
	_, _ = io.ReadAll(conn)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("stalled upload held the relay for %s", elapsed)
	}
	waitFor(t, "slow upload request released", 3*time.Second, func() bool {
		return mgr.Stats().ActiveRequests.Load() == 0
	})
}

func TestDoSSlowReaderReleased(t *testing.T) {
	const bodySize = 64 << 20
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", bodySize))
		w.WriteHeader(http.StatusOK)
		_, _ = io.CopyN(w, zeroReader{}, bodySize)
	}))
	defer target.Close()

	cfg := limitedConfig(t, func(c *config.Config) {
		c.Limits.ResponseWriteTimeout = config.Duration(300 * time.Millisecond)
		c.Limits.MaxRequests = 10
		c.Limits.MaxRequestsPerIP = 10
		c.Limits.MaxTunnels = 10
		c.Limits.MaxTunnelsPerIP = 10
	})
	mgr, relaySrv, _ := newRelay(t, cfg)
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")
	targetURL, _ := url.Parse(target.URL)

	conn, err := net.Dial("tcp", relayAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET %s/ HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n"+
		"Connection: close\r\n\r\n", target.URL, targetURL.Host, sharedBasic())
	// Deliberately do not read the response.
	waitFor(t, "slow reader request active", 2*time.Second, func() bool {
		return mgr.Stats().ActiveRequests.Load() >= 1
	})
	waitFor(t, "slow reader request released", 5*time.Second, func() bool {
		return mgr.Stats().ActiveRequests.Load() == 0
	})
}

func TestDoSRequestRateLimit(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer target.Close()

	cfg := limitedConfig(t, func(c *config.Config) {
		c.Limits.MaxRequests = 100
		c.Limits.MaxRequestsPerIP = 100
		c.Limits.MaxRequestsPerSecond = 1000
		c.Limits.RequestBurst = 1000
		c.Limits.MaxRequestsPerSecondPerIP = 2
		c.Limits.RequestBurstPerIP = 2
		c.Limits.MaxTunnels = 10
		c.Limits.MaxTunnelsPerIP = 10
	})
	mgr, relaySrv, _ := newRelay(t, cfg)
	client := clientVia(t, relaySrv.URL, sharedUser, sharedPassword)

	for i := 0; i < 2; i++ {
		resp, err := client.Get(target.URL)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d status = %d", i, resp.StatusCode)
		}
	}

	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("rate-limited request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("third request status = %d, want 429", resp.StatusCode)
	}
	if mgr.Stats().RejectedRequests.Load() < 1 {
		t.Fatal("request rate rejection was not counted")
	}

	time.Sleep(700 * time.Millisecond)
	resp, err = client.Get(target.URL)
	if err != nil {
		t.Fatalf("recovery request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("recovery status = %d, want 200", resp.StatusCode)
	}
}

func TestDoSAcceptRateLimit(t *testing.T) {
	cfg := limitedConfig(t, func(c *config.Config) {
		c.Limits.MaxConnections = 100
		c.Limits.MaxConnectionsPerIP = 100
		c.Limits.MaxConnectionsPerSecond = 1000
		c.Limits.ConnectionBurst = 1000
		c.Limits.MaxConnectionsPerSecondPerIP = 2
		c.Limits.ConnectionBurstPerIP = 2
	})
	logger := discardLogger()
	mgr, err := relay.NewManager(filepath.Join(t.TempDir(), "config.yaml"), cfg, logger, new(slog.LevelVar), "test")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(mgr.Close)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := relay.NewLimitListener(rawLn, mgr)
	srv := &http.Server{Handler: relay.NewServer(mgr, logger), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	addr := rawLn.Addr().String()

	var held []net.Conn
	for i := 0; i < 2; i++ {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	waitFor(t, "burst connections accepted", 3*time.Second, func() bool {
		return mgr.Stats().ActiveConnections.Load() == 2
	})

	third, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("third dial: %v", err)
	}
	_ = third.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := third.Read(make([]byte, 1)); err == nil {
		t.Fatal("rate-limited connection was not closed")
	}
	third.Close()
	waitFor(t, "rate-limited connection counted", 2*time.Second, func() bool {
		return mgr.Stats().RejectedConnections.Load() >= 1
	})

	time.Sleep(700 * time.Millisecond)
	fourth, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("fourth dial: %v", err)
	}
	waitFor(t, "connection accepted after refill", 2*time.Second, func() bool {
		return mgr.Stats().ActiveConnections.Load() == 3
	})

	for _, c := range held {
		c.Close()
	}
	fourth.Close()
	waitFor(t, "all connections released", 2*time.Second, func() bool {
		return mgr.Stats().ActiveConnections.Load() == 0
	})
}

func TestDoSConnectionLimit(t *testing.T) {
	cfg := limitedConfig(t, func(c *config.Config) {
		c.Limits.MaxConnections = 2
		c.Limits.MaxConnectionsPerIP = 10
	})
	logger := discardLogger()
	mgr, err := relay.NewManager(filepath.Join(t.TempDir(), "config.yaml"), cfg, logger, new(slog.LevelVar), "test")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(mgr.Close)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := relay.NewLimitListener(rawLn, mgr)
	srv := &http.Server{
		Handler:           relay.NewServer(mgr, logger),
		ReadHeaderTimeout: 5 * time.Second,
		MaxHeaderBytes:    cfg.Limits.MaxHeaderBytes,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	addr := rawLn.Addr().String()

	conn1, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn1.Close()
	conn2, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	waitFor(t, "two active connections", 3*time.Second, func() bool {
		return mgr.Stats().ActiveConnections.Load() == 2
	})

	conn3, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("third dial: %v", err)
	}
	_ = conn3.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn3.Read(make([]byte, 1)); err == nil {
		t.Fatal("third connection was not closed by the limit listener")
	}
	conn3.Close()
	waitFor(t, "rejected connection counted", 2*time.Second, func() bool {
		return mgr.Stats().RejectedConnections.Load() >= 1
	})

	conn1.Close()
	waitFor(t, "connection slot released", 2*time.Second, func() bool {
		return mgr.Stats().ActiveConnections.Load() <= 1
	})
	conn4, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("fourth dial: %v", err)
	}
	defer conn4.Close()
	waitFor(t, "replacement connection accepted", 2*time.Second, func() bool {
		return mgr.Stats().ActiveConnections.Load() == 2
	})
	conn2.Close()
	conn4.Close()
	waitFor(t, "all connections released", 2*time.Second, func() bool {
		return mgr.Stats().ActiveConnections.Load() == 0
	})
}

func TestDoSHeaderSizeLimit(t *testing.T) {
	cfg := limitedConfig(t, func(c *config.Config) {
		c.Limits.MaxHeaderBytes = 4096
	})
	logger := discardLogger()
	mgr, err := relay.NewManager(filepath.Join(t.TempDir(), "config.yaml"), cfg, logger, new(slog.LevelVar), "test")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(mgr.Close)

	ts := httptest.NewUnstartedServer(relay.NewServer(mgr, logger))
	ts.Config.MaxHeaderBytes = cfg.Limits.MaxHeaderBytes
	ts.Config.ReadHeaderTimeout = 5 * time.Second
	ts.Start()
	defer ts.Close()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer target.Close()

	relayAddr := strings.TrimPrefix(ts.URL, "http://")
	targetURL, _ := url.Parse(target.URL)
	raw := "GET " + target.URL + " HTTP/1.1\r\nHost: " + targetURL.Host + "\r\nX-Big: " +
		strings.Repeat("a", 10000) + "\r\nProxy-Authorization: " + sharedBasic() + "\r\n\r\n"
	resp, _, err := rawProxyRequest(t, relayAddr, raw, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("oversized request: %v", err)
	}
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge && resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized header status = %d, want 431 or 400", resp.StatusCode)
	}

	client := clientVia(t, ts.URL, sharedUser, sharedPassword)
	good, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("relay did not recover: %v", err)
	}
	good.Body.Close()
	if good.StatusCode != http.StatusOK {
		t.Fatalf("recovery status = %d", good.StatusCode)
	}
}
