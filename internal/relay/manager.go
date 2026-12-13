package relay

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"cloakrelay/internal/config"
)

// Runtime is an immutable snapshot of everything a proxy request needs.
type Runtime struct {
	Config     config.Config
	ActiveName string
	Endpoint   config.Endpoint
	Transport  *http.Transport
	Gen        uint64
	Built      time.Time
}

// Manager swaps Runtime snapshots atomically so in-flight requests keep a
// consistent view while new connections use updated settings.
type Manager struct {
	mu          sync.Mutex
	cfgPath     string
	version     string
	rt          atomic.Pointer[Runtime]
	level       *slog.LevelVar
	log         *slog.Logger
	baseListen  string
	baseAdmin   string
	gen         uint64
	lastHash    [32]byte
	hasHash     bool
	started     time.Time
	stats       *Stats
	conns       *ipLimiter
	acceptRates *rateLimiter
	reqRates    *rateLimiter
}

func NewManager(cfgPath string, cfg config.Config, logger *slog.Logger, level *slog.LevelVar, version string) (*Manager, error) {
	m := &Manager{
		cfgPath:     cfgPath,
		version:     version,
		level:       level,
		log:         logger,
		baseListen:  cfg.Listen,
		baseAdmin:   cfg.AdminListen,
		started:     time.Now(),
		stats:       new(Stats),
		conns:       newIPLimiter(),
		acceptRates: newRateLimiter(),
		reqRates:    newRateLimiter(),
	}
	if data, err := os.ReadFile(cfgPath); err == nil {
		m.lastHash = sha256.Sum256(data)
		m.hasHash = true
	}
	rt, err := m.buildRuntime(cfg, 1)
	if err != nil {
		return nil, err
	}
	m.rt.Store(rt)
	m.gen = rt.Gen
	if level != nil {
		level.Set(levelFor(cfg.Log.Level))
	}
	return m, nil
}

func (m *Manager) Snapshot() *Runtime { return m.rt.Load() }

func (m *Manager) ConfigPath() string { return m.cfgPath }

func (m *Manager) Started() time.Time { return m.started }

func (m *Manager) Version() string { return m.version }

func (m *Manager) Stats() *Stats { return m.stats }

func (m *Manager) buildRuntime(cfg config.Config, gen uint64) (*Runtime, error) {
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	ep, err := cfg.ActiveEndpoint()
	if err != nil {
		return nil, err
	}
	return &Runtime{
		Config:     cfg,
		ActiveName: cfg.ActiveUpstream,
		Endpoint:   ep,
		Transport:  newTransport(cfg, ep),
		Gen:        gen,
		Built:      time.Now(),
	}, nil
}

func newTransport(cfg config.Config, ep config.Endpoint) *http.Transport {
	tr := &http.Transport{
		DialContext:           dialer(cfg.Timeouts.Dial.Value()).DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          200,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       cfg.Timeouts.Idle.Value(),
		ResponseHeaderTimeout: cfg.Timeouts.Header.Value(),
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
	}
	if !ep.IsDirect() {
		tr.Proxy = http.ProxyURL(&url.URL{Scheme: ep.Scheme, Host: ep.Host})
		if ep.Scheme == "https" {
			tr.TLSClientConfig = &tls.Config{
				InsecureSkipVerify: ep.SkipVerify,
				NextProtos:         []string{"http/1.1"},
			}
		}
	}
	return tr
}

func levelFor(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func (m *Manager) checkListeners(cfg config.Config) error {
	if cfg.Listen != m.baseListen {
		return fmt.Errorf("listen changed from %q to %q; restart the relay to move the listener", m.baseListen, cfg.Listen)
	}
	if cfg.AdminListen != m.baseAdmin {
		return fmt.Errorf("admin_listen changed from %q to %q; restart the relay to move the control API", m.baseAdmin, cfg.AdminListen)
	}
	return nil
}

func (m *Manager) swapLocked(rt *Runtime) {
	old := m.rt.Swap(rt)
	if old != nil {
		old.Transport.CloseIdleConnections()
	}
	m.gen = rt.Gen
	if m.level != nil {
		m.level.Set(levelFor(rt.Config.Log.Level))
	}
	m.log.Info("configuration applied",
		"generation", rt.Gen,
		"active_upstream", rt.ActiveName,
		"upstream", rt.Endpoint.String(),
	)
}

func (m *Manager) setHash(sum [32]byte) {
	m.lastHash = sum
	m.hasHash = true
}

// ReloadFile rereads the config file and applies it if valid. Unchanged file
// contents are ignored.
func (m *Manager) ReloadFile() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reloadLocked()
}

func (m *Manager) reloadLocked() error {
	data, err := os.ReadFile(m.cfgPath)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	sum := sha256.Sum256(data)
	if m.hasHash && sum == m.lastHash {
		return nil
	}
	cfg, err := config.Parse(data)
	if err != nil {
		m.setHash(sum)
		return fmt.Errorf("config rejected, keeping previous configuration: %w", err)
	}
	if err := m.checkListeners(*cfg); err != nil {
		m.setHash(sum)
		return err
	}
	rt, err := m.buildRuntime(*cfg, m.gen+1)
	if err != nil {
		m.setHash(sum)
		return err
	}
	m.setHash(sum)
	m.swapLocked(rt)
	return nil
}

func (m *Manager) applyAndPersistLocked(cfg config.Config) error {
	cfg.Normalize()
	if err := m.checkListeners(cfg); err != nil {
		return err
	}
	rt, err := m.buildRuntime(cfg, m.gen+1)
	if err != nil {
		return err
	}
	data, err := config.Marshal(cfg)
	if err != nil {
		rt.Transport.CloseIdleConnections()
		return err
	}
	if err := config.WriteAtomic(m.cfgPath, data); err != nil {
		rt.Transport.CloseIdleConnections()
		return fmt.Errorf("write config: %w", err)
	}
	m.setHash(sha256.Sum256(data))
	m.swapLocked(rt)
	return nil
}

func (m *Manager) UpdatePassword(password string) error {
	if password == "" {
		return errors.New("password must not be empty")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.rt.Load().Config.Clone()
	cfg.Auth.Password = password
	return m.applyAndPersistLocked(cfg)
}

func (m *Manager) UseUpstream(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.rt.Load().Config.Clone()
	if _, ok := cfg.Upstreams[name]; !ok {
		return fmt.Errorf("upstream %q not found", name)
	}
	cfg.ActiveUpstream = name
	return m.applyAndPersistLocked(cfg)
}

func (m *Manager) UpsertUpstream(name string, up config.Upstream) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.rt.Load().Config.Clone()
	cfg.Upstreams[name] = up
	return m.applyAndPersistLocked(cfg)
}

func (m *Manager) RemoveUpstream(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.rt.Load().Config.Clone()
	if _, ok := cfg.Upstreams[name]; !ok {
		return fmt.Errorf("upstream %q not found", name)
	}
	if name == cfg.ActiveUpstream {
		return errors.New("cannot remove the active upstream; switch to another upstream first")
	}
	if len(cfg.Upstreams) <= 1 {
		return errors.New("at least one upstream must remain")
	}
	delete(cfg.Upstreams, name)
	return m.applyAndPersistLocked(cfg)
}

func (m *Manager) TestUpstream(ctx context.Context, name, target string, timeout time.Duration) (time.Duration, error) {
	rt := m.rt.Load()
	up, ok := rt.Config.Upstreams[name]
	if !ok {
		return 0, fmt.Errorf("upstream %q not found", name)
	}
	ep, err := up.Endpoint()
	if err != nil {
		return 0, err
	}
	return TestEndpoint(ctx, ep, target, timeout)
}

type UpstreamStatus struct {
	Name           string `json:"name"`
	Type           string `json:"type"`
	Endpoint       string `json:"endpoint"`
	HasCredentials bool   `json:"has_credentials"`
	SkipVerify     bool   `json:"skip_verify"`
	Active         bool   `json:"active"`
}

type Status struct {
	Version          string                `json:"version"`
	UptimeSeconds    int64                 `json:"uptime_seconds"`
	Listen           string                `json:"listen"`
	AdminListen      string                `json:"admin_listen"`
	ConfigPath       string                `json:"config_path"`
	ActiveUpstream   string                `json:"active_upstream"`
	Upstreams        []UpstreamStatus      `json:"upstreams"`
	Generation       uint64                `json:"generation"`
	AuthUsername     string                `json:"auth_username"`
	AuthAnyUsername  bool                  `json:"auth_any_username"`
	AuthPasswordSet  bool                  `json:"auth_password_set"`
	LogLevel         string                `json:"log_level"`
	Limits           config.RedactedLimits `json:"limits"`
	Stats            RuntimeStats          `json:"stats"`
	LastConfigLoadAt time.Time             `json:"last_config_load_at"`
}

func (m *Manager) Status() Status {
	rt := m.rt.Load()
	cfg := rt.Config
	st := Status{
		Version:          m.version,
		UptimeSeconds:    int64(time.Since(m.started).Seconds()),
		Listen:           cfg.Listen,
		AdminListen:      cfg.AdminListen,
		ConfigPath:       m.cfgPath,
		ActiveUpstream:   cfg.ActiveUpstream,
		Generation:       rt.Gen,
		AuthUsername:     cfg.Auth.Username,
		AuthAnyUsername:  cfg.Auth.Username == "",
		AuthPasswordSet:  cfg.Auth.Password != "",
		LogLevel:         cfg.Log.Level,
		Limits:           cfg.Limits.Redacted(),
		Stats:            m.stats.Snapshot(),
		LastConfigLoadAt: rt.Built,
	}
	for name, up := range cfg.Upstreams {
		item := UpstreamStatus{
			Name:       name,
			Type:       up.Type,
			SkipVerify: up.SkipVerify,
			Active:     name == cfg.ActiveUpstream,
		}
		if ep, err := up.Endpoint(); err == nil {
			item.Endpoint = ep.String()
			item.HasCredentials = ep.HasAuth()
		} else {
			item.Endpoint = "invalid: " + err.Error()
		}
		st.Upstreams = append(st.Upstreams, item)
	}
	sort.Slice(st.Upstreams, func(i, j int) bool { return st.Upstreams[i].Name < st.Upstreams[j].Name })
	return st
}

func (m *Manager) RedactedConfig() config.RedactedConfig {
	return m.rt.Load().Config.Redacted()
}

func (m *Manager) Close() {
	if rt := m.rt.Load(); rt != nil {
		rt.Transport.CloseIdleConnections()
	}
}
