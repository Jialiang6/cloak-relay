package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"cloakrelay/internal/admin"
	"cloakrelay/internal/config"
	"cloakrelay/internal/relay"
)

func mustClient(path string) (*admin.Client, config.Config, error) {
	cfg, err := loadConfig(path)
	if err != nil {
		return nil, config.Config{}, err
	}
	return admin.NewClient(*cfg), *cfg, nil
}

func cmdStatus(args []string) int {
	pathFlag, rest := splitConfig(args)
	fs := newFlagSet("status")
	asJSON := fs.Bool("json", false, "print raw JSON")
	if err := parseFlexible(fs, rest, map[string]bool{}); err != nil {
		return 2
	}
	path := resolveConfig(pathFlag)
	client, _, err := mustClient(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 1
	}
	var st relay.Status
	if err := client.Get(context.Background(), "/status", &st); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *asJSON {
		if err := printJSON(st); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}

	fmt.Printf("CloakRelay %s\n", st.Version)
	fmt.Printf("  config        : %s\n", st.ConfigPath)
	fmt.Printf("  listen        : %s\n", st.Listen)
	fmt.Printf("  admin         : %s\n", st.AdminListen)
	if st.AuthAnyUsername {
		fmt.Printf("  auth          : any username\n")
	} else {
		fmt.Printf("  auth          : username %q\n", st.AuthUsername)
	}
	fmt.Printf("  active        : %s\n", st.ActiveUpstream)
	fmt.Printf("  generation    : %d\n", st.Generation)
	fmt.Printf("  uptime        : %s\n", formatUptime(st.UptimeSeconds))
	fmt.Printf("  log level     : %s\n", st.LogLevel)
	fmt.Printf("  limits        : conns %d/ip %d, requests %d/ip %d, tunnels %d/ip %d\n",
		st.Limits.MaxConnections, st.Limits.MaxConnectionsPerIP,
		st.Limits.MaxRequests, st.Limits.MaxRequestsPerIP,
		st.Limits.MaxTunnels, st.Limits.MaxTunnelsPerIP)
	fmt.Printf("  active        : connections %d, requests %d, tunnels %d\n",
		st.Stats.Connections.Active, st.Stats.Requests.Active, st.Stats.Tunnels.Active)
	fmt.Printf("  rejected      : connections %d, requests %d, tunnels %d\n",
		st.Stats.Connections.Rejected, st.Stats.Requests.Rejected, st.Stats.Tunnels.Rejected)
	fmt.Println("  upstreams:")

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "    NAME\tTYPE\tENDPOINT\tCREDENTIALS\tACTIVE")
	for _, up := range st.Upstreams {
		creds := "no"
		if up.HasCredentials {
			creds = "yes"
		}
		active := ""
		if up.Active {
			active = "yes"
		}
		fmt.Fprintf(tw, "    %s\t%s\t%s\t%s\t%s\n", up.Name, up.Type, up.Endpoint, creds, active)
	}
	_ = tw.Flush()
	return 0
}

func cmdReload(args []string) int {
	pathFlag, rest := splitConfig(args)
	fs := newFlagSet("reload")
	if err := parseFlexible(fs, rest, map[string]bool{}); err != nil {
		return 2
	}
	path := resolveConfig(pathFlag)
	client, _, err := mustClient(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 1
	}
	var out struct {
		OK         bool   `json:"ok"`
		Generation uint64 `json:"generation"`
	}
	if err := client.Post(context.Background(), "/reload", nil, &out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("config reloaded (generation %d)\n", out.Generation)
	return 0
}

func cmdPassword(args []string) int {
	pathFlag, rest := splitConfig(args)
	fs := newFlagSet("password")
	length := fs.Int("length", 24, "generated password length")
	if err := parseFlexible(fs, rest, map[string]bool{"--length": true}); err != nil {
		return 2
	}
	path := resolveConfig(pathFlag)
	client, cfg, err := mustClient(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 1
	}
	newPassword := fs.Arg(0)
	if newPassword == "" {
		newPassword, err = randomString(*length)
		if err != nil {
			fmt.Fprintf(os.Stderr, "generate password: %v\n", err)
			return 1
		}
	}
	var out struct {
		OK         bool   `json:"ok"`
		Generation uint64 `json:"generation"`
	}
	if err := client.Post(context.Background(), "/password", map[string]string{"password": newPassword}, &out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("shared proxy password updated (generation %d)\n", out.Generation)
	user := cfg.Auth.Username
	if user == "" {
		user = "(any username)"
	}
	fmt.Printf("  username: %s\n", user)
	fmt.Printf("  password: %s\n", newPassword)
	fmt.Println("New connections must use this password. Existing CONNECT tunnels keep running.")
	return 0
}

func cmdUse(args []string) int {
	pathFlag, rest := splitConfig(args)
	fs := newFlagSet("use")
	if err := parseFlexible(fs, rest, map[string]bool{}); err != nil {
		return 2
	}
	name := fs.Arg(0)
	if name == "" {
		fmt.Fprintln(os.Stderr, "usage: cloakrelay use <upstream-name>")
		return 2
	}
	path := resolveConfig(pathFlag)
	client, _, err := mustClient(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 1
	}
	var out struct {
		OK         bool   `json:"ok"`
		Active     string `json:"active_upstream"`
		Generation uint64 `json:"generation"`
	}
	if err := client.Post(context.Background(), "/use", map[string]string{"name": name}, &out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("active upstream is now %q (generation %d)\n", out.Active, out.Generation)
	return 0
}

type upstreamJSON struct {
	Type       string `json:"type,omitempty"`
	URL        string `json:"url,omitempty"`
	Address    string `json:"address,omitempty"`
	Username   string `json:"username,omitempty"`
	Password   string `json:"password,omitempty"`
	SkipVerify bool   `json:"skip_verify,omitempty"`
}

func cmdUpstream(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: cloakrelay upstream <list|add|remove|test> [flags]")
		return 2
	}
	switch args[0] {
	case "list", "ls":
		return cmdUpstreamList(args[1:])
	case "add", "set":
		return cmdUpstreamAdd(args[1:])
	case "remove", "rm":
		return cmdUpstreamRemove(args[1:])
	case "test":
		return cmdUpstreamTest(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown upstream subcommand %q\n", args[0])
		return 2
	}
}

func cmdUpstreamList(args []string) int {
	pathFlag, rest := splitConfig(args)
	fs := newFlagSet("upstream list")
	asJSON := fs.Bool("json", false, "print raw JSON")
	if err := parseFlexible(fs, rest, map[string]bool{}); err != nil {
		return 2
	}
	path := resolveConfig(pathFlag)
	client, _, err := mustClient(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 1
	}
	var ups []relay.UpstreamStatus
	if err := client.Get(context.Background(), "/upstreams", &ups); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *asJSON {
		if err := printJSON(ups); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tTYPE\tENDPOINT\tCREDENTIALS\tACTIVE")
	for _, up := range ups {
		creds := "no"
		if up.HasCredentials {
			creds = "yes"
		}
		active := ""
		if up.Active {
			active = "yes"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", up.Name, up.Type, up.Endpoint, creds, active)
	}
	_ = tw.Flush()
	return 0
}

func cmdUpstreamAdd(args []string) int {
	pathFlag, rest := splitConfig(args)
	fs := newFlagSet("upstream add")
	typ := fs.String("type", "proxy", "upstream type: proxy or direct")
	rawURL := fs.String("url", "", "upstream URL, e.g. http://user:pass@host:3128")
	address := fs.String("address", "", "upstream host:port (with --username/--password)")
	username := fs.String("username", "", "upstream username")
	password := fs.String("password", "", "upstream password")
	skipVerify := fs.Bool("skip-verify", false, "skip TLS verification for an https upstream")
	if err := parseFlexible(fs, rest, map[string]bool{
		"--type": true, "--url": true, "--address": true,
		"--username": true, "--password": true,
	}); err != nil {
		return 2
	}
	name := fs.Arg(0)
	if name == "" {
		fmt.Fprintln(os.Stderr, "usage: cloakrelay upstream add <name> (--url URL | --address HOST:PORT [--username U --password P])")
		return 2
	}
	path := resolveConfig(pathFlag)
	client, _, err := mustClient(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 1
	}
	in := upstreamJSON{
		Type:       *typ,
		URL:        *rawURL,
		Address:    *address,
		Username:   *username,
		Password:   *password,
		SkipVerify: *skipVerify,
	}
	var out struct {
		OK         bool   `json:"ok"`
		Name       string `json:"name"`
		Generation uint64 `json:"generation"`
	}
	if err := client.Put(context.Background(), "/upstreams/"+admin.EscapePath(name), in, &out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("upstream %q saved (generation %d)\n", out.Name, out.Generation)
	fmt.Printf("switch to it with: cloakrelay use %s\n", name)
	return 0
}

func cmdUpstreamRemove(args []string) int {
	pathFlag, rest := splitConfig(args)
	fs := newFlagSet("upstream remove")
	if err := parseFlexible(fs, rest, map[string]bool{}); err != nil {
		return 2
	}
	name := fs.Arg(0)
	if name == "" {
		fmt.Fprintln(os.Stderr, "usage: cloakrelay upstream remove <name>")
		return 2
	}
	path := resolveConfig(pathFlag)
	client, _, err := mustClient(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 1
	}
	var out struct {
		OK      bool   `json:"ok"`
		Removed string `json:"removed"`
	}
	if err := client.Delete(context.Background(), "/upstreams/"+admin.EscapePath(name), &out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("upstream %q removed\n", out.Removed)
	return 0
}

func cmdUpstreamTest(args []string) int {
	pathFlag, rest := splitConfig(args)
	fs := newFlagSet("upstream test")
	target := fs.String("target", "www.example.com:443", "target host:port to reach through the upstream")
	timeout := fs.Int("timeout", 10, "timeout in seconds")
	if err := parseFlexible(fs, rest, map[string]bool{"--target": true, "--timeout": true}); err != nil {
		return 2
	}
	name := fs.Arg(0)
	if name == "" {
		fmt.Fprintln(os.Stderr, "usage: cloakrelay upstream test <name> [--target host:port]")
		return 2
	}
	path := resolveConfig(pathFlag)
	client, _, err := mustClient(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*timeout+5)*time.Second)
	defer cancel()
	var out struct {
		OK        bool   `json:"ok"`
		Upstream  string `json:"upstream"`
		Target    string `json:"target"`
		LatencyMS int64  `json:"latency_ms"`
	}
	body := map[string]any{"target": *target, "timeout_seconds": *timeout}
	if err := client.Post(ctx, "/upstreams/"+admin.EscapePath(name)+"/test", body, &out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("upstream %q reached %s in %d ms\n", out.Upstream, out.Target, out.LatencyMS)
	return 0
}

func cmdGenpass(args []string) int {
	fs := newFlagSet("genpass")
	length := fs.Int("length", 24, "password length")
	if err := parseFlexible(fs, args, map[string]bool{"--length": true}); err != nil {
		return 2
	}
	s, err := randomString(*length)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println(s)
	return 0
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func formatUptime(seconds int64) string {
	d := time.Duration(seconds) * time.Second
	if d < time.Minute {
		return d.Truncate(time.Second).String()
	}
	return d.Truncate(time.Second).String()
}
