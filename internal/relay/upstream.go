package relay

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"cloakrelay/internal/config"
)

var errInvalidTarget = errors.New("invalid target address")

func dialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
}

// dialEndpoint opens a TCP (or TLS) connection to the upstream proxy.
func dialEndpoint(ctx context.Context, ep config.Endpoint, timeout time.Duration) (net.Conn, error) {
	raw, err := dialer(timeout).DialContext(ctx, "tcp", ep.Host)
	if err != nil {
		return nil, err
	}
	if ep.Scheme != "https" {
		return raw, nil
	}
	host, _, err := net.SplitHostPort(ep.Host)
	if err != nil {
		raw.Close()
		return nil, err
	}
	tc := tls.Client(raw, &tls.Config{
		ServerName:         host,
		InsecureSkipVerify: ep.SkipVerify,
		NextProtos:         []string{"http/1.1"},
	})
	hctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := tc.HandshakeContext(hctx); err != nil {
		raw.Close()
		return nil, fmt.Errorf("upstream proxy TLS handshake: %w", err)
	}
	return tc, nil
}

// connectThrough asks an upstream proxy for a CONNECT tunnel to target. It
// returns the raw connection and a reader that may already hold buffered bytes
// read while parsing the proxy response.
func connectThrough(ctx context.Context, ep config.Endpoint, target string, dialTimeout, headerTimeout time.Duration) (net.Conn, io.Reader, error) {
	conn, err := dialEndpoint(ctx, ep, dialTimeout)
	if err != nil {
		return nil, nil, err
	}
	if headerTimeout <= 0 {
		headerTimeout = 30 * time.Second
	}
	if err := conn.SetDeadline(time.Now().Add(headerTimeout)); err != nil {
		conn.Close()
		return nil, nil, err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "CONNECT %s HTTP/1.1\r\n", target)
	fmt.Fprintf(&b, "Host: %s\r\n", target)
	b.WriteString("User-Agent: CloakRelay\r\n")
	if ep.HasAuth() {
		fmt.Fprintf(&b, "Proxy-Authorization: %s\r\n", ep.BasicAuth())
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(conn, b.String()); err != nil {
		conn.Close()
		return nil, nil, fmt.Errorf("write upstream CONNECT: %w", err)
	}

	br := bufio.NewReader(conn)
	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Host: target},
		Host:   target,
		Header: make(http.Header),
	}
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, nil, fmt.Errorf("read upstream CONNECT response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		// Do not retain or return the upstream response body: a proxy's error
		// page could echo account details. The status code is enough for logs.
		resp.Body.Close()
		conn.Close()
		return nil, nil, fmt.Errorf("upstream proxy refused CONNECT with status %d", resp.StatusCode)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, br, nil
}

// directConnect dials target directly.
func directConnect(ctx context.Context, target string, timeout time.Duration) (net.Conn, error) {
	return dialer(timeout).DialContext(ctx, "tcp", target)
}

// TestEndpoint verifies that an upstream can reach target. It is used by the
// admin API's "upstream test" command.
func TestEndpoint(ctx context.Context, ep config.Endpoint, target string, timeout time.Duration) (time.Duration, error) {
	normalized, err := normalizeConnectTarget(target)
	if err != nil {
		return 0, err
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	var conn net.Conn
	if ep.IsDirect() {
		conn, err = directConnect(ctx, normalized, timeout)
	} else {
		conn, _, err = connectThrough(ctx, ep, normalized, timeout, timeout)
	}
	if err != nil {
		return 0, err
	}
	conn.Close()
	return time.Since(start), nil
}
