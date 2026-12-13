package relay

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Stats are live counters exposed through /status. They are useful for
// spotting abuse and for the DoS regression tests.
type Stats struct {
	ActiveConnections   atomic.Int64
	RejectedConnections atomic.Int64
	ActiveRequests      atomic.Int64
	RejectedRequests    atomic.Int64
	ActiveTunnels       atomic.Int64
	RejectedTunnels     atomic.Int64
}

type StatCounter struct {
	Active   int64 `json:"active"`
	Rejected int64 `json:"rejected"`
}

type RuntimeStats struct {
	Connections StatCounter `json:"connections"`
	Requests    StatCounter `json:"requests"`
	Tunnels     StatCounter `json:"tunnels"`
}

func (s *Stats) Snapshot() RuntimeStats {
	return RuntimeStats{
		Connections: StatCounter{Active: s.ActiveConnections.Load(), Rejected: s.RejectedConnections.Load()},
		Requests:    StatCounter{Active: s.ActiveRequests.Load(), Rejected: s.RejectedRequests.Load()},
		Tunnels:     StatCounter{Active: s.ActiveTunnels.Load(), Rejected: s.RejectedTunnels.Load()},
	}
}

// ipLimiter bounds concurrent holders globally and per source IP. Entries are
// removed as soon as an IP has no active holders, so the map stays bounded by
// the global limit.
type ipLimiter struct {
	mu     sync.Mutex
	global int
	perIP  map[string]int
}

func newIPLimiter() *ipLimiter {
	return &ipLimiter{perIP: make(map[string]int)}
}

func (l *ipLimiter) acquire(ip string, maxGlobal, maxPerIP int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if maxGlobal > 0 && l.global >= maxGlobal {
		return false
	}
	if maxPerIP > 0 && l.perIP[ip] >= maxPerIP {
		return false
	}
	l.global++
	l.perIP[ip]++
	return true
}

func (l *ipLimiter) release(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.global > 0 {
		l.global--
	}
	if n := l.perIP[ip]; n <= 1 {
		delete(l.perIP, ip)
	} else {
		l.perIP[ip] = n - 1
	}
}

// tokenBucket implements a simple refilling-bucket rate limit.
type tokenBucket struct {
	tokens float64
	last   time.Time
}

type rateLimiter struct {
	mu      sync.Mutex
	global  tokenBucket
	buckets map[string]*tokenBucket
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{buckets: make(map[string]*tokenBucket)}
}

// allow consumes one token for the source IP first and only then one global
// token. Checking the per-IP bucket first is important: otherwise a single
// abusive IP could drain the global bucket with connections that its own
// bucket would have rejected, starving other clients.
func (l *rateLimiter) allow(ip string, globalRate, globalBurst, ipRate, ipBurst int) bool {
	if globalRate <= 0 || ipRate <= 0 {
		return true
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	b := l.buckets[ip]
	if b == nil {
		b = &tokenBucket{tokens: float64(ipBurst), last: now}
		l.buckets[ip] = b
	}
	if !takeTokens(b, now, float64(ipRate), float64(ipBurst)) {
		return false
	}
	if !takeTokens(&l.global, now, float64(globalRate), float64(globalBurst)) {
		return false
	}
	if len(l.buckets) > 8192 {
		for k, v := range l.buckets {
			if now.Sub(v.last) > 30*time.Second {
				delete(l.buckets, k)
			}
		}
		if len(l.buckets) > 65536 {
			l.buckets = make(map[string]*tokenBucket)
		}
	}
	return true
}

func takeTokens(b *tokenBucket, now time.Time, rate, burst float64) bool {
	if b.last.IsZero() {
		b.tokens = burst
	} else if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * rate
		if b.tokens > burst {
			b.tokens = burst
		}
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func hostFromAddr(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return host
}

// NewLimitListener wraps ln so that excess concurrent connections are accepted
// and immediately closed. Limits are read from the manager's current runtime,
// so hot config edits apply to new connections.
func NewLimitListener(ln net.Listener, mgr *Manager) net.Listener {
	return &limitListener{
		Listener:  ln,
		mgr:       mgr,
		rejectLog: newLogRateLimiter(1, time.Second),
	}
}

type limitListener struct {
	net.Listener
	mgr       *Manager
	rejectLog *logRateLimiter
}

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		rt := l.mgr.Snapshot()
		lim := rt.Config.Limits
		ip := hostFromAddr(conn.RemoteAddr())
		if !l.mgr.acceptRates.allow(ip,
			lim.MaxConnectionsPerSecond, lim.ConnectionBurst,
			lim.MaxConnectionsPerSecondPerIP, lim.ConnectionBurstPerIP) {
			l.mgr.stats.RejectedConnections.Add(1)
			_ = conn.Close()
			if ok, suppressed := l.rejectLog.take(); ok {
				l.mgr.log.Warn("connection rate limit reached; connection closed",
					"client", ip, "suppressed", suppressed)
			}
			continue
		}
		if !l.mgr.conns.acquire(ip, lim.MaxConnections, lim.MaxConnectionsPerIP) {
			l.mgr.stats.RejectedConnections.Add(1)
			_ = conn.Close()
			if ok, suppressed := l.rejectLog.take(); ok {
				l.mgr.log.Warn("connection limit reached; excess connection closed",
					"client", ip, "suppressed", suppressed)
			}
			continue
		}
		l.mgr.stats.ActiveConnections.Add(1)
		return &limitedConn{
			Conn: conn,
			release: func() {
				l.mgr.stats.ActiveConnections.Add(-1)
				l.mgr.conns.release(ip)
			},
		}, nil
	}
}

type limitedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// logRateLimiter allows at most limit events per window and reports how many
// events were suppressed since the previous allowed event.
type logRateLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	start   time.Time
	count   int
	dropped int
}

func newLogRateLimiter(limit int, window time.Duration) *logRateLimiter {
	if window <= 0 {
		window = time.Second
	}
	return &logRateLimiter{limit: limit, window: window}
}

func (l *logRateLimiter) take() (allowed bool, suppressed int) {
	if l.limit <= 0 {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.start.IsZero() || now.Sub(l.start) >= l.window {
		suppressed = l.dropped
		l.start = now
		l.count = 1
		l.dropped = 0
		return true, suppressed
	}
	if l.count < l.limit {
		l.count++
		return true, 0
	}
	l.dropped++
	return false, 0
}

// idleTracker closes a tunnel after a period with no bytes in either direction.
type idleTracker struct {
	last     atomic.Int64
	done     chan struct{}
	stopOnce sync.Once
}

func newIdleTracker() *idleTracker {
	t := &idleTracker{done: make(chan struct{})}
	t.touch()
	return t
}

func (t *idleTracker) touch() {
	t.last.Store(time.Now().UnixNano())
}

func (t *idleTracker) stop() {
	t.stopOnce.Do(func() { close(t.done) })
}

func (t *idleTracker) watch(timeout time.Duration, closeFn func()) {
	if timeout <= 0 {
		return
	}
	go func() {
		interval := timeout / 4
		if interval < 100*time.Millisecond {
			interval = 100 * time.Millisecond
		}
		if interval > time.Minute {
			interval = time.Minute
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-t.done:
				return
			case <-ticker.C:
				if time.Since(time.Unix(0, t.last.Load())) >= timeout {
					closeFn()
					return
				}
			}
		}
	}()
}

type activityConn struct {
	net.Conn
	tracker *idleTracker
}

func (c activityConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.tracker.touch()
	}
	return n, err
}

func (c activityConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.tracker.touch()
	}
	return n, err
}

func (c activityConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

type activityReader struct {
	r       io.Reader
	tracker *idleTracker
}

func (r activityReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.tracker.touch()
	}
	return n, err
}

type activityRWC struct {
	rw      io.ReadWriteCloser
	tracker *idleTracker
}

func (r activityRWC) Read(p []byte) (int, error) {
	n, err := r.rw.Read(p)
	if n > 0 {
		r.tracker.touch()
	}
	return n, err
}

func (r activityRWC) Write(p []byte) (int, error) {
	n, err := r.rw.Write(p)
	if n > 0 {
		r.tracker.touch()
	}
	return n, err
}

func (r activityRWC) Close() error {
	return r.rw.Close()
}
