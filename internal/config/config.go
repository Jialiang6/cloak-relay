package config

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	DefaultListen      = "0.0.0.0:8080"
	DefaultAdminListen = "127.0.0.1:8081"
	DefaultDial        = 15 * time.Second
	DefaultHeader      = 30 * time.Second
	DefaultIdle        = 90 * time.Second

	// Global caps are the last line of defense. Per-IP caps are sized for one
	// person running many concurrent search subagents (and for a small team
	// sharing a NAT egress IP): ~20 subagents can hold dozens of tunnels and
	// HTTP requests at once, so a value like 32 tunnels per IP would throttle
	// ordinary work. Each per-IP cap stays a small fraction of its global cap
	// so one abusive client cannot starve the rest of the team.
	DefaultMaxConnections        = 4096
	DefaultMaxConnectionsPerIP   = 512
	DefaultMaxConnPerSecond      = 2000
	DefaultConnBurst             = 4000
	DefaultMaxConnPerSecondPerIP = 200
	DefaultConnBurstPerIP        = 400
	DefaultMaxRequests           = 2048
	DefaultMaxRequestsPerIP      = 256
	DefaultMaxReqPerSecond       = 5000
	DefaultReqBurst              = 10000
	DefaultMaxReqPerSecondPerIP  = 500
	DefaultReqBurstPerIP         = 1000
	DefaultMaxTunnels            = 1024
	DefaultMaxTunnelsPerIP       = 128
	DefaultIdleTunnelTimeout     = 10 * time.Minute
	DefaultRequestIdleTimeout    = 5 * time.Minute
	DefaultResponseWriteIdle     = 2 * time.Minute
	DefaultMaxHeaderBytes        = 64 << 10
)

var upstreamNameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

type Config struct {
	Listen           string              `yaml:"listen"`
	AdminListen      string              `yaml:"admin_listen"`
	AdminToken       string              `yaml:"admin_token"`
	AdminAllowRemote bool                `yaml:"admin_allow_remote,omitempty"`
	Auth             Auth                `yaml:"auth"`
	ActiveUpstream   string              `yaml:"active_upstream"`
	Upstreams        map[string]Upstream `yaml:"upstreams"`
	Timeouts         Timeouts            `yaml:"timeouts"`
	Limits           Limits              `yaml:"limits"`
	Log              Log                 `yaml:"log"`
}

// Limits bounds the resources a single client (or all clients together) can
// consume. They keep one abusive client from starving the rest of the team.
// All values must be positive; zero values are replaced by defaults.
type Limits struct {
	MaxConnections               int      `yaml:"max_connections"`
	MaxConnectionsPerIP          int      `yaml:"max_connections_per_ip"`
	MaxConnectionsPerSecond      int      `yaml:"max_connections_per_second"`
	ConnectionBurst              int      `yaml:"connection_burst"`
	MaxConnectionsPerSecondPerIP int      `yaml:"max_connections_per_second_per_ip"`
	ConnectionBurstPerIP         int      `yaml:"connection_burst_per_ip"`
	MaxRequests                  int      `yaml:"max_requests"`
	MaxRequestsPerIP             int      `yaml:"max_requests_per_ip"`
	MaxRequestsPerSecond         int      `yaml:"max_requests_per_second"`
	RequestBurst                 int      `yaml:"request_burst"`
	MaxRequestsPerSecondPerIP    int      `yaml:"max_requests_per_second_per_ip"`
	RequestBurstPerIP            int      `yaml:"request_burst_per_ip"`
	MaxTunnels                   int      `yaml:"max_tunnels"`
	MaxTunnelsPerIP              int      `yaml:"max_tunnels_per_ip"`
	IdleTunnelTimeout            Duration `yaml:"idle_tunnel_timeout"`
	RequestIdleTimeout           Duration `yaml:"request_idle_timeout"`
	ResponseWriteTimeout         Duration `yaml:"response_write_timeout"`
	MaxHeaderBytes               int      `yaml:"max_header_bytes"`
}

type Auth struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type Upstream struct {
	Type       string `yaml:"type"`
	URL        string `yaml:"url,omitempty"`
	Address    string `yaml:"address,omitempty"`
	Username   string `yaml:"username,omitempty"`
	Password   string `yaml:"password,omitempty"`
	SkipVerify bool   `yaml:"skip_verify,omitempty"`
}

type Timeouts struct {
	Dial   Duration `yaml:"dial"`
	Header Duration `yaml:"header"`
	Idle   Duration `yaml:"idle"`
}

type Log struct {
	Level string `yaml:"level"`
}

type Duration time.Duration

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string
	if err := node.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalYAML() (interface{}, error) {
	return time.Duration(d).String(), nil
}

func (d Duration) Value() time.Duration { return time.Duration(d) }

// Endpoint is a resolved upstream. For direct upstreams Scheme is "direct" and
// Host is empty. For proxy upstreams Host is always host:port.
type Endpoint struct {
	Scheme     string
	Host       string
	Username   string
	Password   string
	SkipVerify bool
}

func (e Endpoint) IsDirect() bool { return e.Scheme == "direct" }

func (e Endpoint) HasAuth() bool { return e.Username != "" }

// String is the only representation safe to log or return over the admin API:
// it never includes the upstream username or password.
func (e Endpoint) String() string {
	if e.IsDirect() {
		return "direct"
	}
	return e.Scheme + "://" + e.Host
}

func (e Endpoint) BasicAuth() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(e.Username+":"+e.Password))
}

func Default() Config {
	return Config{
		Listen:      DefaultListen,
		AdminListen: DefaultAdminListen,
		Timeouts: Timeouts{
			Dial:   Duration(DefaultDial),
			Header: Duration(DefaultHeader),
			Idle:   Duration(DefaultIdle),
		},
		Limits: Limits{
			MaxConnections:               DefaultMaxConnections,
			MaxConnectionsPerIP:          DefaultMaxConnectionsPerIP,
			MaxConnectionsPerSecond:      DefaultMaxConnPerSecond,
			ConnectionBurst:              DefaultConnBurst,
			MaxConnectionsPerSecondPerIP: DefaultMaxConnPerSecondPerIP,
			ConnectionBurstPerIP:         DefaultConnBurstPerIP,
			MaxRequests:                  DefaultMaxRequests,
			MaxRequestsPerIP:             DefaultMaxRequestsPerIP,
			MaxRequestsPerSecond:         DefaultMaxReqPerSecond,
			RequestBurst:                 DefaultReqBurst,
			MaxRequestsPerSecondPerIP:    DefaultMaxReqPerSecondPerIP,
			RequestBurstPerIP:            DefaultReqBurstPerIP,
			MaxTunnels:                   DefaultMaxTunnels,
			MaxTunnelsPerIP:              DefaultMaxTunnelsPerIP,
			IdleTunnelTimeout:            Duration(DefaultIdleTunnelTimeout),
			RequestIdleTimeout:           Duration(DefaultRequestIdleTimeout),
			ResponseWriteTimeout:         Duration(DefaultResponseWriteIdle),
			MaxHeaderBytes:               DefaultMaxHeaderBytes,
		},
		Log:       Log{Level: "info"},
		Upstreams: map[string]Upstream{},
	}
}

func (c Config) Clone() Config {
	out := c
	out.Upstreams = make(map[string]Upstream, len(c.Upstreams))
	for k, v := range c.Upstreams {
		out.Upstreams[k] = v
	}
	return out
}

// Normalize fills defaults and canonicalizes values. It does not validate.
func (c *Config) Normalize() {
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	if c.AdminListen == "" {
		c.AdminListen = DefaultAdminListen
	}
	if c.Timeouts.Dial <= 0 {
		c.Timeouts.Dial = Duration(DefaultDial)
	}
	if c.Timeouts.Header <= 0 {
		c.Timeouts.Header = Duration(DefaultHeader)
	}
	if c.Timeouts.Idle <= 0 {
		c.Timeouts.Idle = Duration(DefaultIdle)
	}
	if c.Limits.MaxConnections <= 0 {
		c.Limits.MaxConnections = DefaultMaxConnections
	}
	if c.Limits.MaxConnectionsPerIP <= 0 {
		c.Limits.MaxConnectionsPerIP = DefaultMaxConnectionsPerIP
	}
	if c.Limits.MaxConnectionsPerSecond <= 0 {
		c.Limits.MaxConnectionsPerSecond = DefaultMaxConnPerSecond
	}
	if c.Limits.ConnectionBurst <= 0 {
		c.Limits.ConnectionBurst = DefaultConnBurst
	}
	if c.Limits.MaxConnectionsPerSecondPerIP <= 0 {
		c.Limits.MaxConnectionsPerSecondPerIP = DefaultMaxConnPerSecondPerIP
	}
	if c.Limits.ConnectionBurstPerIP <= 0 {
		c.Limits.ConnectionBurstPerIP = DefaultConnBurstPerIP
	}
	if c.Limits.MaxRequests <= 0 {
		c.Limits.MaxRequests = DefaultMaxRequests
	}
	if c.Limits.MaxRequestsPerIP <= 0 {
		c.Limits.MaxRequestsPerIP = DefaultMaxRequestsPerIP
	}
	if c.Limits.MaxRequestsPerSecond <= 0 {
		c.Limits.MaxRequestsPerSecond = DefaultMaxReqPerSecond
	}
	if c.Limits.RequestBurst <= 0 {
		c.Limits.RequestBurst = DefaultReqBurst
	}
	if c.Limits.MaxRequestsPerSecondPerIP <= 0 {
		c.Limits.MaxRequestsPerSecondPerIP = DefaultMaxReqPerSecondPerIP
	}
	if c.Limits.RequestBurstPerIP <= 0 {
		c.Limits.RequestBurstPerIP = DefaultReqBurstPerIP
	}
	if c.Limits.MaxTunnels <= 0 {
		c.Limits.MaxTunnels = DefaultMaxTunnels
	}
	if c.Limits.MaxTunnelsPerIP <= 0 {
		c.Limits.MaxTunnelsPerIP = DefaultMaxTunnelsPerIP
	}
	if c.Limits.IdleTunnelTimeout <= 0 {
		c.Limits.IdleTunnelTimeout = Duration(DefaultIdleTunnelTimeout)
	}
	if c.Limits.RequestIdleTimeout <= 0 {
		c.Limits.RequestIdleTimeout = Duration(DefaultRequestIdleTimeout)
	}
	if c.Limits.ResponseWriteTimeout <= 0 {
		c.Limits.ResponseWriteTimeout = Duration(DefaultResponseWriteIdle)
	}
	if c.Limits.MaxHeaderBytes <= 0 {
		c.Limits.MaxHeaderBytes = DefaultMaxHeaderBytes
	}
	c.Log.Level = strings.ToLower(strings.TrimSpace(c.Log.Level))
	if c.Log.Level == "" {
		c.Log.Level = "info"
	}
	if c.Upstreams == nil {
		c.Upstreams = map[string]Upstream{}
	}
	for name, up := range c.Upstreams {
		up.Type = strings.ToLower(strings.TrimSpace(up.Type))
		if up.Type == "" {
			up.Type = "proxy"
		}
		up.URL = strings.TrimSpace(up.URL)
		up.Address = strings.TrimSpace(up.Address)
		c.Upstreams[name] = up
	}
	if c.ActiveUpstream == "" && len(c.Upstreams) == 1 {
		for name := range c.Upstreams {
			c.ActiveUpstream = name
		}
	}
}

func (c Config) Validate() error {
	if err := validateListenAddr(c.Listen, "listen"); err != nil {
		return err
	}
	if err := validateListenAddr(c.AdminListen, "admin_listen"); err != nil {
		return err
	}
	if !c.AdminAllowRemote && !isLoopbackHost(hostPart(c.AdminListen)) {
		return fmt.Errorf("admin_listen %q is not loopback; set admin_allow_remote: true to expose the control API", c.AdminListen)
	}
	if c.AdminToken == "" {
		return errors.New("admin_token must not be empty")
	}
	if len(c.AdminToken) < 16 {
		return errors.New("admin_token must be at least 16 characters")
	}
	if c.Auth.Password == "" {
		return errors.New("auth.password must not be empty")
	}
	if strings.Contains(c.Auth.Username, ":") {
		return errors.New("auth.username must not contain ':'")
	}
	if len(c.Upstreams) == 0 {
		return errors.New("at least one upstream must be configured")
	}
	for name, up := range c.Upstreams {
		if !upstreamNameRE.MatchString(name) {
			return fmt.Errorf("upstream name %q may only contain letters, digits, '.', '_' and '-'", name)
		}
		if _, err := up.Endpoint(); err != nil {
			return fmt.Errorf("upstreams.%s: %w", name, err)
		}
	}
	if c.ActiveUpstream == "" {
		return errors.New("active_upstream is required when more than one upstream is configured")
	}
	if _, ok := c.Upstreams[c.ActiveUpstream]; !ok {
		return fmt.Errorf("active_upstream %q is not defined under upstreams", c.ActiveUpstream)
	}
	if c.Listen == c.AdminListen {
		return errors.New("listen and admin_listen must be different addresses")
	}
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("log.level must be debug, info, warn or error (got %q)", c.Log.Level)
	}
	if err := c.Limits.validate(); err != nil {
		return err
	}
	return nil
}

func (l Limits) validate() error {
	if l.MaxConnections <= 0 || l.MaxConnectionsPerIP <= 0 {
		return errors.New("limits.max_connections and limits.max_connections_per_ip must be positive")
	}
	if l.MaxConnectionsPerSecond <= 0 || l.ConnectionBurst <= 0 ||
		l.MaxConnectionsPerSecondPerIP <= 0 || l.ConnectionBurstPerIP <= 0 {
		return errors.New("limits connection rate and burst values must be positive")
	}
	if l.MaxRequests <= 0 || l.MaxRequestsPerIP <= 0 {
		return errors.New("limits.max_requests and limits.max_requests_per_ip must be positive")
	}
	if l.MaxRequestsPerSecond <= 0 || l.RequestBurst <= 0 ||
		l.MaxRequestsPerSecondPerIP <= 0 || l.RequestBurstPerIP <= 0 {
		return errors.New("limits request rate and burst values must be positive")
	}
	if l.MaxTunnels <= 0 || l.MaxTunnelsPerIP <= 0 {
		return errors.New("limits.max_tunnels and limits.max_tunnels_per_ip must be positive")
	}
	if l.MaxTunnels > l.MaxRequests {
		return errors.New("limits.max_tunnels must not exceed limits.max_requests (a tunnel also holds a request slot)")
	}
	if l.MaxTunnelsPerIP > l.MaxRequestsPerIP {
		return errors.New("limits.max_tunnels_per_ip must not exceed limits.max_requests_per_ip")
	}
	if l.IdleTunnelTimeout.Value() <= 0 || l.RequestIdleTimeout.Value() <= 0 || l.ResponseWriteTimeout.Value() <= 0 {
		return errors.New("limits timeouts must be positive durations")
	}
	if l.MaxHeaderBytes < 4096 || l.MaxHeaderBytes > 1<<20 {
		return errors.New("limits.max_header_bytes must be between 4096 and 1048576")
	}
	return nil
}

func (c Config) ActiveEndpoint() (Endpoint, error) {
	up, ok := c.Upstreams[c.ActiveUpstream]
	if !ok {
		return Endpoint{}, fmt.Errorf("active_upstream %q is not defined", c.ActiveUpstream)
	}
	return up.Endpoint()
}

// Warnings returns non-fatal hints worth printing at startup.
func (c Config) Warnings() []string {
	var out []string
	if len(c.Auth.Password) < 12 {
		out = append(out, "auth.password is shorter than 12 characters")
	}
	if len(c.AdminToken) < 32 {
		out = append(out, "admin_token is shorter than 32 characters")
	}
	if ep, err := c.ActiveEndpoint(); err == nil {
		if ep.IsDirect() {
			out = append(out, "active upstream is direct: traffic will leave this machine without an upstream proxy")
		}
		if !ep.IsDirect() && ep.HasAuth() && ep.Scheme == "http" {
			out = append(out, "upstream credentials are sent over plaintext HTTP to "+ep.Host+"; anyone who can sniff that network path can read them. Use an https:// upstream where possible.")
		}
		if !ep.IsDirect() && ep.SkipVerify {
			out = append(out, "upstream TLS certificate verification is disabled (skip_verify: true)")
		}
	}
	if host := hostPart(c.Listen); host == "" || host == "0.0.0.0" || host == "::" {
		out = append(out, "listen is bound to all interfaces; make sure this machine's intranet address is the one shared with the team")
	}
	return out
}

func (u Upstream) Endpoint() (Endpoint, error) {
	t := strings.ToLower(strings.TrimSpace(u.Type))
	if t == "" {
		t = "proxy"
	}
	switch t {
	case "direct":
		if u.URL != "" || u.Address != "" || u.Username != "" || u.Password != "" || u.SkipVerify {
			return Endpoint{}, errors.New("direct upstream cannot set url, address, username, password or skip_verify")
		}
		return Endpoint{Scheme: "direct"}, nil
	case "proxy":
		return proxyEndpoint(u)
	default:
		return Endpoint{}, fmt.Errorf("unknown upstream type %q (use direct or proxy)", u.Type)
	}
}

func proxyEndpoint(u Upstream) (Endpoint, error) {
	if u.URL != "" && u.Address != "" {
		return Endpoint{}, errors.New("set either url or address, not both")
	}
	if u.URL == "" && u.Address == "" {
		return Endpoint{}, errors.New("proxy upstream requires url or address")
	}

	if u.URL != "" {
		if u.Username != "" || u.Password != "" {
			return Endpoint{}, errors.New("put credentials in url, or use address + username + password (not both)")
		}
		parsed, err := url.Parse(u.URL)
		if err != nil {
			// Do not wrap the parse error: it can contain the raw URL,
			// including the real username and password.
			return Endpoint{}, errors.New("invalid upstream url")
		}
		scheme := strings.ToLower(parsed.Scheme)
		if scheme != "http" && scheme != "https" {
			return Endpoint{}, fmt.Errorf("unsupported upstream scheme %q (use http or https)", parsed.Scheme)
		}
		if parsed.Host == "" {
			return Endpoint{}, errors.New("url is missing host")
		}
		if (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
			return Endpoint{}, errors.New("upstream url must not contain a path, query or fragment")
		}
		host, err := ensurePort(parsed.Host, scheme)
		if err != nil {
			return Endpoint{}, err
		}
		var user, pass string
		if parsed.User != nil {
			user = parsed.User.Username()
			pass, _ = parsed.User.Password()
		}
		if (user == "") != (pass == "") {
			return Endpoint{}, errors.New("url must include both username and password, or neither")
		}
		return Endpoint{
			Scheme:     scheme,
			Host:       host,
			Username:   user,
			Password:   pass,
			SkipVerify: u.SkipVerify,
		}, nil
	}

	host, err := ensurePort(u.Address, "http")
	if err != nil {
		return Endpoint{}, err
	}
	if (u.Username == "") != (u.Password == "") {
		return Endpoint{}, errors.New("username and password must be set together")
	}
	return Endpoint{
		Scheme:     "http",
		Host:       host,
		Username:   u.Username,
		Password:   u.Password,
		SkipVerify: u.SkipVerify,
	}, nil
}

// ensurePort validates host:port and supplies the scheme's default port when
// the address omits one.
func ensurePort(addr, scheme string) (string, error) {
	if strings.ContainsAny(addr, " \t\r\n/") {
		return "", fmt.Errorf("invalid upstream address %q", addr)
	}
	if host, port, err := net.SplitHostPort(addr); err == nil {
		if host == "" {
			return "", fmt.Errorf("invalid upstream address %q: empty host", addr)
		}
		if err := validatePort(port); err != nil {
			return "", fmt.Errorf("invalid upstream address %q: %w", addr, err)
		}
		return net.JoinHostPort(host, port), nil
	}
	// No port. Accept a bare hostname or a bracketed IPv6 literal.
	var host string
	if strings.HasPrefix(addr, "[") && strings.HasSuffix(addr, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(addr, "["), "]")
	} else {
		if strings.Contains(addr, ":") {
			return "", fmt.Errorf("invalid upstream address %q: use host:port (bracket IPv6 literals)", addr)
		}
		host = addr
	}
	if host == "" {
		return "", fmt.Errorf("invalid upstream address %q", addr)
	}
	port := "80"
	if scheme == "https" {
		port = "443"
	}
	return net.JoinHostPort(host, port), nil
}

func validateListenAddr(addr, field string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s %q must be host:port: %w", field, addr, err)
	}
	if err := validatePort(port); err != nil {
		return fmt.Errorf("%s %q: %w", field, addr, err)
	}
	if host != "" && strings.ContainsAny(host, " \t\r\n/") {
		return fmt.Errorf("%s %q has an invalid host", field, addr)
	}
	return nil
}

func validatePort(port string) error {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("invalid port %q", port)
	}
	return nil
}

func hostPart(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	return host
}

func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Parse decodes and validates a config document.
func Parse(data []byte) (*Config, error) {
	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("config file is empty")
		}
		return nil, fmt.Errorf("parse config: %w", err)
	}
	var extra struct{}
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("config file must contain exactly one YAML document")
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Load reads, parses and validates a config file, returning the raw bytes so
// callers can hash what they loaded.
func Load(path string) (*Config, []byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, data, err
	}
	return cfg, data, nil
}

// Marshal renders a config with the standard file header.
func Marshal(cfg Config) ([]byte, error) {
	body, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	header := "# CloakRelay configuration. Keep this file readable by the relay user only.\n" +
		"# Edits are hot-reloaded within about half a second; listener address changes need a restart.\n" +
		"# Real upstream credentials stay in this file and are never shown to clients or logs.\n"
	return append([]byte(header), body...), nil
}

// WriteAtomic writes data to path via a temporary file in the same directory.
func WriteAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, ".cloakrelay-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// RedactedConfig is safe to serialize to the admin API or logs.
type RedactedConfig struct {
	Listen           string                      `json:"listen"`
	AdminListen      string                      `json:"admin_listen"`
	AdminAllowRemote bool                        `json:"admin_allow_remote"`
	AuthUsername     string                      `json:"auth_username"`
	AuthAnyUsername  bool                        `json:"auth_any_username"`
	AuthPasswordSet  bool                        `json:"auth_password_set"`
	ActiveUpstream   string                      `json:"active_upstream"`
	Upstreams        map[string]RedactedUpstream `json:"upstreams"`
	Timeouts         RedactedTimeouts            `json:"timeouts"`
	Limits           RedactedLimits              `json:"limits"`
	LogLevel         string                      `json:"log_level"`
}

type RedactedLimits struct {
	MaxConnections               int    `json:"max_connections"`
	MaxConnectionsPerIP          int    `json:"max_connections_per_ip"`
	MaxConnectionsPerSecond      int    `json:"max_connections_per_second"`
	ConnectionBurst              int    `json:"connection_burst"`
	MaxConnectionsPerSecondPerIP int    `json:"max_connections_per_second_per_ip"`
	ConnectionBurstPerIP         int    `json:"connection_burst_per_ip"`
	MaxRequests                  int    `json:"max_requests"`
	MaxRequestsPerIP             int    `json:"max_requests_per_ip"`
	MaxRequestsPerSecond         int    `json:"max_requests_per_second"`
	RequestBurst                 int    `json:"request_burst"`
	MaxRequestsPerSecondPerIP    int    `json:"max_requests_per_second_per_ip"`
	RequestBurstPerIP            int    `json:"request_burst_per_ip"`
	MaxTunnels                   int    `json:"max_tunnels"`
	MaxTunnelsPerIP              int    `json:"max_tunnels_per_ip"`
	IdleTunnelTimeout            string `json:"idle_tunnel_timeout"`
	RequestIdleTimeout           string `json:"request_idle_timeout"`
	ResponseWriteTimeout         string `json:"response_write_timeout"`
	MaxHeaderBytes               int    `json:"max_header_bytes"`
}

func (l Limits) Redacted() RedactedLimits {
	return RedactedLimits{
		MaxConnections:               l.MaxConnections,
		MaxConnectionsPerIP:          l.MaxConnectionsPerIP,
		MaxConnectionsPerSecond:      l.MaxConnectionsPerSecond,
		ConnectionBurst:              l.ConnectionBurst,
		MaxConnectionsPerSecondPerIP: l.MaxConnectionsPerSecondPerIP,
		ConnectionBurstPerIP:         l.ConnectionBurstPerIP,
		MaxRequests:                  l.MaxRequests,
		MaxRequestsPerIP:             l.MaxRequestsPerIP,
		MaxRequestsPerSecond:         l.MaxRequestsPerSecond,
		RequestBurst:                 l.RequestBurst,
		MaxRequestsPerSecondPerIP:    l.MaxRequestsPerSecondPerIP,
		RequestBurstPerIP:            l.RequestBurstPerIP,
		MaxTunnels:                   l.MaxTunnels,
		MaxTunnelsPerIP:              l.MaxTunnelsPerIP,
		IdleTunnelTimeout:            l.IdleTunnelTimeout.Value().String(),
		RequestIdleTimeout:           l.RequestIdleTimeout.Value().String(),
		ResponseWriteTimeout:         l.ResponseWriteTimeout.Value().String(),
		MaxHeaderBytes:               l.MaxHeaderBytes,
	}
}

type RedactedUpstream struct {
	Type           string `json:"type"`
	Endpoint       string `json:"endpoint"`
	HasCredentials bool   `json:"has_credentials"`
	SkipVerify     bool   `json:"skip_verify"`
}

type RedactedTimeouts struct {
	Dial   string `json:"dial"`
	Header string `json:"header"`
	Idle   string `json:"idle"`
}

func (c Config) Redacted() RedactedConfig {
	out := RedactedConfig{
		Listen:           c.Listen,
		AdminListen:      c.AdminListen,
		AdminAllowRemote: c.AdminAllowRemote,
		AuthUsername:     c.Auth.Username,
		AuthAnyUsername:  c.Auth.Username == "",
		AuthPasswordSet:  c.Auth.Password != "",
		ActiveUpstream:   c.ActiveUpstream,
		Upstreams:        make(map[string]RedactedUpstream, len(c.Upstreams)),
		Timeouts: RedactedTimeouts{
			Dial:   c.Timeouts.Dial.Value().String(),
			Header: c.Timeouts.Header.Value().String(),
			Idle:   c.Timeouts.Idle.Value().String(),
		},
		Limits:   c.Limits.Redacted(),
		LogLevel: c.Log.Level,
	}
	for name, up := range c.Upstreams {
		ep, err := up.Endpoint()
		item := RedactedUpstream{Type: up.Type, SkipVerify: up.SkipVerify}
		if err == nil {
			item.Endpoint = ep.String()
			item.HasCredentials = ep.HasAuth()
		} else {
			item.Endpoint = "invalid: " + err.Error()
		}
		out.Upstreams[name] = item
	}
	return out
}
