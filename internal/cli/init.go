package cli

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"cloakrelay/internal/config"
)

func cmdInit(args []string) int {
	pathFlag, rest := splitConfig(args)
	fs := newFlagSet("init")
	force := fs.Bool("force", false, "overwrite an existing config file")
	listen := fs.String("listen", config.DefaultListen, "proxy listen address")
	adminListen := fs.String("admin-listen", config.DefaultAdminListen, "admin API listen address")
	upstream := fs.String("upstream", "", "real upstream proxy URL, e.g. http://user:pass@10.0.0.1:3128")
	upstreamName := fs.String("upstream-name", "corp", "name for the upstream created from --upstream")
	username := fs.String("username", "team", "shared username clients must use (empty accepts any)")
	password := fs.String("password", "", "shared client password (generated when empty)")
	adminToken := fs.String("admin-token", "", "admin API token (generated when empty)")
	if err := parseFlexible(fs, rest, map[string]bool{
		"--listen": true, "--admin-listen": true, "--upstream": true,
		"--upstream-name": true, "--username": true, "--password": true,
		"--admin-token": true,
	}); err != nil {
		return 2
	}

	path := resolveConfig(pathFlag)
	if _, err := os.Stat(path); err == nil && !*force {
		fmt.Fprintf(os.Stderr, "config file %s already exists (use --force to overwrite)\n", path)
		return 1
	}

	cfg := config.Default()
	cfg.Listen = *listen
	cfg.AdminListen = *adminListen
	cfg.Auth.Username = *username

	pw := *password
	generatedPassword := false
	if pw == "" {
		var err error
		pw, err = randomString(24)
		if err != nil {
			fmt.Fprintf(os.Stderr, "generate password: %v\n", err)
			return 1
		}
		generatedPassword = true
	}
	cfg.Auth.Password = pw

	token := *adminToken
	if token == "" {
		var err error
		token, err = randomString(32)
		if err != nil {
			fmt.Fprintf(os.Stderr, "generate admin token: %v\n", err)
			return 1
		}
	}
	cfg.AdminToken = token

	hasUpstream := *upstream != ""
	if hasUpstream {
		if *upstreamName == "direct" {
			fmt.Fprintln(os.Stderr, "upstream name \"direct\" is reserved; choose another name")
			return 1
		}
		cfg.Upstreams[*upstreamName] = config.Upstream{Type: "proxy", URL: *upstream}
		cfg.ActiveUpstream = *upstreamName
		cfg.Upstreams["direct"] = config.Upstream{Type: "direct"}
	} else {
		cfg.Upstreams["direct"] = config.Upstream{Type: "direct"}
		cfg.ActiveUpstream = "direct"
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "invalid init options: %v\n", err)
		return 1
	}

	template := initTemplate(cfg, hasUpstream)
	if _, err := config.Parse([]byte(template)); err != nil {
		fmt.Fprintf(os.Stderr, "internal error: generated config is invalid: %v\n", err)
		return 1
	}
	if err := config.WriteAtomic(path, []byte(template)); err != nil {
		fmt.Fprintf(os.Stderr, "write %s: %v\n", path, err)
		return 1
	}

	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	fmt.Printf("Wrote %s\n\n", abs)
	fmt.Printf("Proxy listener : %s\n", cfg.Listen)
	fmt.Printf("Admin API      : %s (loopback only)\n", cfg.AdminListen)
	if hasUpstream {
		fmt.Printf("Active upstream: %s (proxy)\n", cfg.ActiveUpstream)
	} else {
		fmt.Printf("Active upstream: direct\n")
	}
	if cfg.Auth.Username == "" {
		fmt.Printf("Team auth      : any username / password %s\n", pw)
	} else {
		fmt.Printf("Team auth      : username %q / password %s\n", cfg.Auth.Username, pw)
	}
	if generatedPassword {
		fmt.Println("\nSave this password: it is stored in the config file and can be rotated with `cloakrelay password`.")
	}

	host, port := splitListen(cfg.Listen)
	if host == "" || host == "0.0.0.0" || host == "::" || isLoopback(host) {
		host = suggestIntranetIP()
	}
	userForURL := cfg.Auth.Username
	if userForURL == "" {
		userForURL = "team"
	}
	proxyURL := (&url.URL{
		Scheme: "http",
		User:   url.UserPassword(userForURL, pw),
		Host:   net.JoinHostPort(host, port),
	}).String()

	fmt.Println("\nNext steps:")
	step := 1
	if !hasUpstream {
		fmt.Printf("  %d. Edit the config and add your real upstream proxy, then run `cloakrelay use corp`.\n", step)
		fmt.Println("     (Skip this if this machine already has direct internet access.)")
		step++
	}
	fmt.Printf("  %d. Start the relay:  cloakrelay serve\n", step)
	fmt.Printf("  %d. Team proxy URL:   %s\n", step+1, proxyURL)
	fmt.Println("     Windows PowerShell:")
	fmt.Printf("       $env:HTTP_PROXY=\"%s\"\n", proxyURL)
	fmt.Println("       $env:HTTPS_PROXY=$env:HTTP_PROXY")
	fmt.Printf("     curl -x %s https://example.com\n", proxyURL)
	fmt.Println("\nAdmin commands (run on this machine): cloakrelay status | use <name> | password | upstream test <name>")
	return 0
}

func initTemplate(cfg config.Config, hasUpstream bool) string {
	var b strings.Builder
	b.WriteString("# CloakRelay configuration. Keep this file readable by the relay user only.\n")
	b.WriteString("# Edits are hot-reloaded within about half a second; listener address changes need a restart.\n")
	b.WriteString("# The team only knows the proxy address and the shared password below.\n")
	b.WriteString("# Real upstream credentials stay in this file and are never shown to clients or logs.\n\n")
	fmt.Fprintf(&b, "listen: %q\n", cfg.Listen)
	fmt.Fprintf(&b, "admin_listen: %q\n", cfg.AdminListen)
	fmt.Fprintf(&b, "admin_token: %q\n", cfg.AdminToken)
	b.WriteString("# admin_allow_remote: false   # only set true if you must expose the control API off-box\n\n")

	b.WriteString("auth:\n")
	b.WriteString("  # Clients may use this username. Leave empty to accept any username.\n")
	fmt.Fprintf(&b, "  username: %q\n", cfg.Auth.Username)
	b.WriteString("  # Shared password handed to the team. Rotate with: cloakrelay password\n")
	fmt.Fprintf(&b, "  password: %q\n\n", cfg.Auth.Password)

	fmt.Fprintf(&b, "active_upstream: %q\n\n", cfg.ActiveUpstream)
	b.WriteString("upstreams:\n")
	if hasUpstream {
		fmt.Fprintf(&b, "  %s:\n", cfg.ActiveUpstream)
		b.WriteString("    type: proxy\n")
		fmt.Fprintf(&b, "    url: %q\n", cfg.Upstreams[cfg.ActiveUpstream].URL)
		b.WriteString("    # skip_verify: true   # for an https:// upstream with a self-signed certificate\n\n")
		b.WriteString("  direct:\n")
		b.WriteString("    type: direct\n\n")
	} else {
		b.WriteString("  direct:\n")
		b.WriteString("    type: direct\n\n")
		b.WriteString("  # Add your corporate/upstream HTTP proxy here. Real credentials stay here and\n")
		b.WriteString("  # are never sent to clients. Then switch with: cloakrelay use corp\n")
		b.WriteString("  # corp:\n")
		b.WriteString("  #   type: proxy\n")
		b.WriteString("  #   url: \"http://realuser:realpass@10.0.0.1:3128\"\n")
		b.WriteString("  #   # skip_verify: true\n\n")
	}
	b.WriteString("timeouts:\n")
	fmt.Fprintf(&b, "  dial: %q\n", cfg.Timeouts.Dial.Value().String())
	fmt.Fprintf(&b, "  header: %q\n", cfg.Timeouts.Header.Value().String())
	fmt.Fprintf(&b, "  idle: %q\n\n", cfg.Timeouts.Idle.Value().String())

	b.WriteString("limits:\n")
	b.WriteString("  # Bound a single abusive client; raise per-IP values if the team is behind NAT.\n")
	fmt.Fprintf(&b, "  max_connections: %d\n", cfg.Limits.MaxConnections)
	fmt.Fprintf(&b, "  max_connections_per_ip: %d\n", cfg.Limits.MaxConnectionsPerIP)
	fmt.Fprintf(&b, "  max_connections_per_second: %d\n", cfg.Limits.MaxConnectionsPerSecond)
	fmt.Fprintf(&b, "  connection_burst: %d\n", cfg.Limits.ConnectionBurst)
	fmt.Fprintf(&b, "  max_connections_per_second_per_ip: %d\n", cfg.Limits.MaxConnectionsPerSecondPerIP)
	fmt.Fprintf(&b, "  connection_burst_per_ip: %d\n", cfg.Limits.ConnectionBurstPerIP)
	fmt.Fprintf(&b, "  max_requests: %d\n", cfg.Limits.MaxRequests)
	fmt.Fprintf(&b, "  max_requests_per_ip: %d\n", cfg.Limits.MaxRequestsPerIP)
	fmt.Fprintf(&b, "  max_requests_per_second: %d\n", cfg.Limits.MaxRequestsPerSecond)
	fmt.Fprintf(&b, "  request_burst: %d\n", cfg.Limits.RequestBurst)
	fmt.Fprintf(&b, "  max_requests_per_second_per_ip: %d\n", cfg.Limits.MaxRequestsPerSecondPerIP)
	fmt.Fprintf(&b, "  request_burst_per_ip: %d\n", cfg.Limits.RequestBurstPerIP)
	fmt.Fprintf(&b, "  max_tunnels: %d\n", cfg.Limits.MaxTunnels)
	fmt.Fprintf(&b, "  max_tunnels_per_ip: %d\n", cfg.Limits.MaxTunnelsPerIP)
	fmt.Fprintf(&b, "  idle_tunnel_timeout: %q\n", cfg.Limits.IdleTunnelTimeout.Value().String())
	fmt.Fprintf(&b, "  request_idle_timeout: %q\n", cfg.Limits.RequestIdleTimeout.Value().String())
	fmt.Fprintf(&b, "  response_write_timeout: %q\n", cfg.Limits.ResponseWriteTimeout.Value().String())
	fmt.Fprintf(&b, "  max_header_bytes: %d\n\n", cfg.Limits.MaxHeaderBytes)

	b.WriteString("log:\n")
	fmt.Fprintf(&b, "  level: %q\n", cfg.Log.Level)
	return b.String()
}

func splitListen(addr string) (host, port string) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", "8080"
	}
	return host, port
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func suggestIntranetIP() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "<this-machine-ip>"
	}
	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() {
			continue
		}
		if ip := ipnet.IP.To4(); ip != nil {
			return ip.String()
		}
	}
	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() {
			continue
		}
		return ipnet.IP.String()
	}
	return "<this-machine-ip>"
}
