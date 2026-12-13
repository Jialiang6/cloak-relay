package relay

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"sort"
	"strings"
	"time"
)

// Server is the client-facing HTTP proxy handler.
type Server struct {
	mgr *Manager
	log *slog.Logger

	reqs        *ipLimiter
	tunnels     *ipLimiter
	authLog     *logRateLimiter
	upstreamLog *logRateLimiter
	limitLog    *logRateLimiter
}

func NewServer(mgr *Manager, logger *slog.Logger) *Server {
	return &Server{
		mgr:         mgr,
		log:         logger,
		reqs:        newIPLimiter(),
		tunnels:     newIPLimiter(),
		authLog:     newLogRateLimiter(5, time.Second),
		upstreamLog: newLogRateLimiter(5, time.Second),
		limitLog:    newLogRateLimiter(2, time.Second),
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			s.log.Error("panic while serving proxy request",
				"panic", rec,
				"client", clientIP(r),
				"stack", string(debug.Stack()),
			)
		}
	}()

	rt := s.mgr.Snapshot()
	if rt == nil {
		http.Error(w, "relay is not ready", http.StatusServiceUnavailable)
		return
	}

	ip := clientIP(r)
	lim := rt.Config.Limits
	if !s.mgr.reqRates.allow(ip,
		lim.MaxRequestsPerSecond, lim.RequestBurst,
		lim.MaxRequestsPerSecondPerIP, lim.RequestBurstPerIP) {
		s.mgr.Stats().RejectedRequests.Add(1)
		w.Header().Set("Retry-After", "1")
		http.Error(w, "429 request rate limit", http.StatusTooManyRequests)
		if ok, suppressed := s.limitLog.take(); ok {
			s.log.Warn("request rate limit reached", "client", ip, "suppressed", suppressed)
		}
		return
	}
	if !s.reqs.acquire(ip, lim.MaxRequests, lim.MaxRequestsPerIP) {
		s.mgr.Stats().RejectedRequests.Add(1)
		w.Header().Set("Retry-After", "1")
		http.Error(w, "429 too many in-flight requests", http.StatusTooManyRequests)
		if ok, suppressed := s.limitLog.take(); ok {
			s.log.Warn("request limit reached", "client", ip, "suppressed", suppressed)
		}
		return
	}
	s.mgr.Stats().ActiveRequests.Add(1)
	defer func() {
		s.mgr.Stats().ActiveRequests.Add(-1)
		s.reqs.release(ip)
	}()

	if !Authenticate(r.Header, rt.Config.Auth) {
		w.Header().Set("Proxy-Authenticate", `Basic realm="CloakRelay"`)
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		if ok, suppressed := s.authLog.take(); ok {
			s.log.Info("proxy authentication rejected",
				"client", ip,
				"method", r.Method,
				"target", requestTarget(r),
				"suppressed", suppressed,
			)
		}
		return
	}

	if r.Method == http.MethodConnect {
		if !s.tunnels.acquire(ip, lim.MaxTunnels, lim.MaxTunnelsPerIP) {
			s.mgr.Stats().RejectedTunnels.Add(1)
			w.Header().Set("Retry-After", "1")
			http.Error(w, "429 too many tunnels", http.StatusTooManyRequests)
			if ok, suppressed := s.limitLog.take(); ok {
				s.log.Warn("tunnel limit reached", "client", ip, "suppressed", suppressed)
			}
			return
		}
		s.mgr.Stats().ActiveTunnels.Add(1)
		defer func() {
			s.mgr.Stats().ActiveTunnels.Add(-1)
			s.tunnels.release(ip)
		}()
		s.handleConnect(w, r, rt)
		return
	}
	s.handleForward(w, r, rt, ip)
}

func (s *Server) handleForward(w http.ResponseWriter, r *http.Request, rt *Runtime, ip string) {
	lim := rt.Config.Limits
	if r.URL == nil || !r.URL.IsAbs() || r.URL.Host == "" {
		http.Error(w, "this endpoint is an HTTP proxy; send absolute-form requests or CONNECT", http.StatusBadRequest)
		return
	}
	if !strings.EqualFold(r.URL.Scheme, "http") {
		http.Error(w, "this proxy supports plain http and CONNECT only", http.StatusBadRequest)
		return
	}
	if !validHost(r.URL.Hostname()) {
		http.Error(w, "400 invalid target host", http.StatusBadRequest)
		return
	}

	upgrade := isUpgradeRequest(r.Header)
	if upgrade {
		if !s.tunnels.acquire(ip, lim.MaxTunnels, lim.MaxTunnelsPerIP) {
			s.mgr.Stats().RejectedTunnels.Add(1)
			w.Header().Set("Retry-After", "1")
			http.Error(w, "429 too many tunnels", http.StatusTooManyRequests)
			if ok, suppressed := s.limitLog.take(); ok {
				s.log.Warn("tunnel limit reached", "client", ip, "suppressed", suppressed)
			}
			return
		}
		s.mgr.Stats().ActiveTunnels.Add(1)
		defer func() {
			s.mgr.Stats().ActiveTunnels.Add(-1)
			s.tunnels.release(ip)
		}()
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	outReq.Header = r.Header.Clone()
	outReq.Close = false
	stripHopByHop(outReq.Header, upgrade)
	if !rt.Endpoint.IsDirect() && rt.Endpoint.HasAuth() {
		outReq.Header.Set("Proxy-Authorization", rt.Endpoint.BasicAuth())
	}

	rc := http.NewResponseController(w)
	if idle := lim.RequestIdleTimeout.Value(); idle > 0 && outReq.Body != nil && outReq.Body != http.NoBody {
		_ = rc.SetReadDeadline(time.Now().Add(idle))
		outReq.Body = &idleBody{rc: rc, body: outReq.Body, idle: idle}
		defer rc.SetReadDeadline(time.Time{})
	}

	start := time.Now()
	resp, err := rt.Transport.RoundTrip(outReq)
	if err != nil {
		if ok, suppressed := s.upstreamLog.take(); ok {
			s.log.Warn("upstream request failed",
				"client", ip,
				"method", r.Method,
				"target", requestTarget(r),
				"upstream", rt.ActiveName,
				"error", err,
				"suppressed", suppressed,
			)
		}
		http.Error(w, "502 bad gateway", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	// Never relay an upstream proxy authentication failure. The upstream's
	// 407 body may echo its realm or account name, and the client cannot act
	// on it anyway. Turn it into an opaque gateway error.
	if !rt.Endpoint.IsDirect() && resp.StatusCode == http.StatusProxyAuthRequired {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if ok, suppressed := s.upstreamLog.take(); ok {
			s.log.Warn("upstream proxy rejected relay credentials",
				"upstream", rt.ActiveName,
				"status", resp.StatusCode,
				"suppressed", suppressed,
			)
		}
		http.Error(w, "502 bad gateway: upstream proxy authentication failed", http.StatusBadGateway)
		return
	}

	if resp.StatusCode == http.StatusSwitchingProtocols {
		if !upgrade {
			http.Error(w, "502 unexpected protocol switch from upstream", http.StatusBadGateway)
			return
		}
		s.relayUpgrade(w, r, resp, rt)
		return
	}

	stripHopByHop(resp.Header, false)
	copyHeader(w.Header(), resp.Header)

	// Announce and later forward HTTP trailers.
	trailerKeys := make([]string, 0, len(resp.Trailer))
	for k := range resp.Trailer {
		trailerKeys = append(trailerKeys, k)
	}
	if len(trailerKeys) > 0 {
		sort.Strings(trailerKeys)
		w.Header()["Trailer"] = trailerKeys
	}

	writeIdle := lim.ResponseWriteTimeout.Value()
	if writeIdle > 0 {
		_ = rc.SetWriteDeadline(time.Now().Add(writeIdle))
		defer rc.SetWriteDeadline(time.Time{})
	}
	w.WriteHeader(resp.StatusCode)
	cw := &countingWriter{w: w}
	fw := &flushWriter{w: cw, rc: rc, idle: writeIdle}
	if _, err := io.Copy(fw, resp.Body); err != nil {
		s.log.Debug("response copy interrupted",
			"client", clientIP(r),
			"target", requestTarget(r),
			"error", err,
		)
	}
	for k, values := range resp.Trailer {
		for _, v := range values {
			w.Header().Add(http.TrailerPrefix+k, v)
		}
	}

	s.log.Debug("proxied request",
		"client", clientIP(r),
		"method", r.Method,
		"target", requestTarget(r),
		"status", resp.StatusCode,
		"bytes", cw.n,
		"duration_ms", time.Since(start).Milliseconds(),
		"upstream", rt.ActiveName,
	)
}

func (s *Server) relayUpgrade(w http.ResponseWriter, r *http.Request, resp *http.Response, rt *Runtime) {
	upstream, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		http.Error(w, "502 upstream upgrade is not relaying", http.StatusBadGateway)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		upstream.Close()
		http.Error(w, "502 response writer does not support hijacking", http.StatusBadGateway)
		return
	}
	client, clientBuf, err := hijacker.Hijack()
	if err != nil {
		upstream.Close()
		s.log.Warn("upgrade hijack failed", "error", err)
		return
	}

	var head strings.Builder
	fmt.Fprintf(&head, "HTTP/1.1 %d %s\r\n", resp.StatusCode, http.StatusText(resp.StatusCode))
	_ = resp.Header.Write(&head)
	head.WriteString("\r\n")
	if _, err := io.WriteString(client, head.String()); err != nil {
		client.Close()
		upstream.Close()
		return
	}

	tracker := newIdleTracker()
	tracker.watch(rt.Config.Limits.IdleTunnelTimeout.Value(), func() {
		_ = client.Close()
		_ = upstream.Close()
	})
	defer tracker.stop()

	start := time.Now()
	toUp, toDown := tunnelStreams(
		activityConn{Conn: client, tracker: tracker},
		activityReader{r: clientBuf.Reader, tracker: tracker},
		activityRWC{rw: upstream, tracker: tracker},
		activityReader{r: upstream, tracker: tracker},
	)
	s.log.Debug("upgrade tunnel closed",
		"client", clientIP(r),
		"target", requestTarget(r),
		"upstream", rt.ActiveName,
		"to_upstream", toUp,
		"to_client", toDown,
		"duration_ms", time.Since(start).Milliseconds(),
	)
}

func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request, rt *Runtime) {
	target, err := normalizeConnectTarget(r.Host)
	if err != nil {
		http.Error(w, "400 invalid CONNECT target", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	var (
		upstream net.Conn
		upReader io.Reader
	)
	if rt.Endpoint.IsDirect() {
		upstream, err = directConnect(ctx, target, rt.Config.Timeouts.Dial.Value())
	} else {
		upstream, upReader, err = connectThrough(ctx, rt.Endpoint, target,
			rt.Config.Timeouts.Dial.Value(), rt.Config.Timeouts.Header.Value())
	}
	if err != nil {
		if ok, suppressed := s.upstreamLog.take(); ok {
			s.log.Warn("CONNECT failed",
				"client", clientIP(r),
				"target", target,
				"upstream", rt.ActiveName,
				"error", err,
				"suppressed", suppressed,
			)
		}
		http.Error(w, "502 bad gateway", http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		upstream.Close()
		http.Error(w, "502 response writer does not support hijacking", http.StatusBadGateway)
		return
	}
	client, clientBuf, err := hijacker.Hijack()
	if err != nil {
		upstream.Close()
		s.log.Warn("CONNECT hijack failed", "error", err)
		return
	}
	if _, err := clientBuf.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		client.Close()
		upstream.Close()
		return
	}
	if err := clientBuf.Flush(); err != nil {
		client.Close()
		upstream.Close()
		return
	}

	if upReader == nil {
		upReader = upstream
	}
	tracker := newIdleTracker()
	tracker.watch(rt.Config.Limits.IdleTunnelTimeout.Value(), func() {
		_ = client.Close()
		_ = upstream.Close()
	})
	defer tracker.stop()

	start := time.Now()
	toUp, toDown := tunnelTCP(
		activityConn{Conn: client, tracker: tracker},
		activityReader{r: clientBuf.Reader, tracker: tracker},
		activityConn{Conn: upstream, tracker: tracker},
		activityReader{r: upReader, tracker: tracker},
	)
	s.log.Debug("CONNECT tunnel closed",
		"client", clientIP(r),
		"target", target,
		"upstream", rt.ActiveName,
		"to_upstream", toUp,
		"to_client", toDown,
		"duration_ms", time.Since(start).Milliseconds(),
	)
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

type flushWriter struct {
	w    io.Writer
	rc   *http.ResponseController
	idle time.Duration
}

func (f *flushWriter) Write(p []byte) (int, error) {
	if f.idle > 0 {
		_ = f.rc.SetWriteDeadline(time.Now().Add(f.idle))
	}
	n, err := f.w.Write(p)
	_ = f.rc.Flush()
	return n, err
}

// idleBody extends the client's read deadline whenever the request body makes
// progress, so a stalled upload cannot hold a request slot forever.
type idleBody struct {
	rc   *http.ResponseController
	body io.ReadCloser
	idle time.Duration
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if n > 0 && b.idle > 0 {
		_ = b.rc.SetReadDeadline(time.Now().Add(b.idle))
	}
	return n, err
}

func (b *idleBody) Close() error { return b.body.Close() }

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func requestTarget(r *http.Request) string {
	if r.Method == http.MethodConnect {
		return r.Host
	}
	if r.URL != nil && r.URL.Host != "" {
		return r.URL.Host
	}
	return r.Host
}
