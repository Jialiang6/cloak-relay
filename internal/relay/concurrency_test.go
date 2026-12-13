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

	"cloakrelay/internal/relay"
)

// dialConnect is goroutine-safe (no testing.T calls) so the concurrency tests
// can inspect status codes without racing on FailNow.
func dialConnect(relayAddr, target string) (net.Conn, *bufio.Reader, int, error) {
	conn, err := net.DialTimeout("tcp", relayAddr, 5*time.Second)
	if err != nil {
		return nil, nil, 0, err
	}
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
		target, target, sharedBasic())
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Host: target}, Host: target}
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		conn.Close()
		return nil, nil, resp.StatusCode, nil
	}
	_ = conn.SetReadDeadline(time.Time{})
	return conn, br, resp.StatusCode, nil
}

// A person running ~20 search subagents can hold dozens of concurrent HTTPS
// tunnels at once. The default per-IP tunnel cap must sit above that ordinary
// workload; dos_test.go still proves the cap rejects abuse.
func TestDefaultLimitsAllowConcurrentTunnels(t *testing.T) {
	const tunnels = 64
	targetAddr := startHoldTarget(t)
	mgr, relaySrv, _ := newRelay(t, directConfig(t))
	relayAddr := strings.TrimPrefix(relaySrv.URL, "http://")

	type connResult struct {
		conn net.Conn
		code int
		err  error
	}
	results := make(chan connResult, tunnels)
	for i := 0; i < tunnels; i++ {
		go func() {
			conn, _, code, err := dialConnect(relayAddr, targetAddr)
			results <- connResult{conn: conn, code: code, err: err}
		}()
	}

	var held []net.Conn
	defer func() {
		for _, c := range held {
			_ = c.Close()
		}
	}()
	rejected := map[int]int{}
	for i := 0; i < tunnels; i++ {
		r := <-results
		if r.err != nil {
			t.Fatalf("tunnel %d: %v", i, r.err)
		}
		if r.code != http.StatusOK {
			if r.conn != nil {
				_ = r.conn.Close()
			}
			rejected[r.code]++
			continue
		}
		held = append(held, r.conn)
	}
	if len(held) != tunnels {
		t.Fatalf("default limits accepted only %d/%d concurrent tunnels from one IP (rejections: %v); "+
			"raise limits.max_tunnels_per_ip so one person's subagents are not throttled", len(held), tunnels, rejected)
	}

	for _, c := range held {
		_ = c.Close()
	}
	waitFor(t, "tunnels released", 3*time.Second, func() bool {
		return mgr.Stats().ActiveTunnels.Load() == 0
	})
}

// Plain-HTTP search traffic (and any non-CONNECT client) holds request slots.
// The default per-IP request cap must accommodate a burst of subagents.
func TestDefaultLimitsAllowConcurrentRequests(t *testing.T) {
	const requests = 128
	started := make(chan struct{}, requests)
	release := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer target.Close()

	mgr, relaySrv, _ := newRelay(t, directConfig(t))
	client := clientVia(t, relaySrv.URL, sharedUser, sharedPassword)

	results := make(chan int, requests)
	var wg sync.WaitGroup
	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get(target.URL)
			if err != nil {
				results <- -1
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			results <- resp.StatusCode
		}()
	}

	deadline := time.After(5 * time.Second)
waitStarted:
	for i := 0; i < requests; i++ {
		select {
		case <-started:
		case <-deadline:
			break waitStarted
		}
	}
	close(release)
	wg.Wait()
	close(results)

	ok, rejected := 0, 0
	for code := range results {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusTooManyRequests:
			rejected++
		}
	}
	if ok != requests {
		t.Fatalf("default limits let only %d/%d concurrent requests from one IP through (%d got 429); "+
			"raise limits.max_requests_per_ip for shared-NAT teams", ok, requests, rejected)
	}
	waitFor(t, "request slots released", 3*time.Second, func() bool {
		return mgr.Stats().ActiveRequests.Load() == 0
	})
}

// Agents open many fresh connections in a short burst. The default per-IP
// accept rate and burst must absorb that instead of closing connections at the
// TCP layer before the request is even seen.
func TestDefaultLimitsAllowConnectionBurst(t *testing.T) {
	const burst = 300
	logger := discardLogger()
	mgr, err := relay.NewManager(filepath.Join(t.TempDir(), "config.yaml"), directConfig(t), logger, new(slog.LevelVar), "test")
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

	conns := make([]net.Conn, 0, burst)
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	for i := 0; i < burst; i++ {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		conns = append(conns, c)
	}
	waitFor(t, "burst connections accepted", 5*time.Second, func() bool {
		return mgr.Stats().ActiveConnections.Load() == burst
	})
	if rejected := mgr.Stats().RejectedConnections.Load(); rejected != 0 {
		t.Fatalf("default accept limits closed %d/%d connections from one IP; "+
			"raise limits.connection_burst_per_ip / max_connections_per_second_per_ip", rejected, burst)
	}

	for _, c := range conns {
		_ = c.Close()
	}
	waitFor(t, "burst connections released", 5*time.Second, func() bool {
		return mgr.Stats().ActiveConnections.Load() == 0
	})
}
