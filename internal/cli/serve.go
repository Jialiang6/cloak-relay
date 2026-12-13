package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"syscall"
	"time"

	"cloakrelay/internal/admin"
	"cloakrelay/internal/relay"
)

func cmdServe(args []string, version string) int {
	pathFlag, rest := splitConfig(args)
	fs := newFlagSet("serve")
	noWatch := fs.Bool("no-watch", false, "disable config file hot reload")
	if err := parseFlexible(fs, rest, map[string]bool{}); err != nil {
		return 2
	}
	path := resolveConfig(pathFlag)
	cfg, err := loadConfig(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 1
	}

	levelVar := new(slog.LevelVar)
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: levelVar}))

	mgr, err := relay.NewManager(path, *cfg, logger, levelVar, version)
	if err != nil {
		logger.Error("cannot start relay", "error", err)
		return 1
	}
	defer mgr.Close()

	rawLn, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		logger.Error("cannot open proxy listener", "listen", cfg.Listen, "error", err)
		return 1
	}
	ln := relay.NewLimitListener(rawLn, mgr)
	proxySrv := &http.Server{
		Handler:           relay.NewServer(mgr, logger),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    cfg.Limits.MaxHeaderBytes,
	}

	adm := admin.NewServer(cfg.AdminListen, mgr, logger)
	if err := adm.Start(); err != nil {
		ln.Close()
		logger.Error("cannot open admin listener", "admin_listen", cfg.AdminListen, "error", err)
		return 1
	}

	proxyErr := make(chan error, 1)
	go func() {
		err := proxySrv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		proxyErr <- err
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if !*noWatch {
		go relay.WatchFile(ctx, path, 500*time.Millisecond, mgr.ReloadFile, logger)
	}

	rt := mgr.Snapshot()
	authUser := rt.Config.Auth.Username
	if authUser == "" {
		authUser = "(any username)"
	}
	logger.Info("CloakRelay started",
		"version", version,
		"listen", cfg.Listen,
		"admin_listen", adm.Addr(),
		"config", absPath(path),
		"active_upstream", rt.ActiveName,
		"upstream", rt.Endpoint.String(),
		"auth_user", authUser,
		"limits", fmt.Sprintf("conns %d/ip %d, requests %d/ip %d, tunnels %d/ip %d",
			cfg.Limits.MaxConnections, cfg.Limits.MaxConnectionsPerIP,
			cfg.Limits.MaxRequests, cfg.Limits.MaxRequestsPerIP,
			cfg.Limits.MaxTunnels, cfg.Limits.MaxTunnelsPerIP),
	)
	if runtime.GOOS != "windows" {
		if abs, err := filepath.Abs(path); err == nil {
			if info, statErr := os.Stat(abs); statErr == nil && info.Mode().Perm()&0o077 != 0 {
				logger.Warn("config file is readable by other users; restrict it to the relay user", "path", abs, "mode", info.Mode().Perm().String())
			}
		}
	}
	for _, warning := range cfg.Warnings() {
		logger.Warn(warning)
	}

	exitCode := 0
	select {
	case <-ctx.Done():
		logger.Info("shutting down")
	case err := <-proxyErr:
		if err != nil {
			logger.Error("proxy listener stopped", "error", err)
			exitCode = 1
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := proxySrv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("proxy shutdown incomplete", "error", err)
	}
	if err := adm.Shutdown(shutdownCtx); err != nil {
		logger.Warn("admin API shutdown incomplete", "error", err)
	}
	return exitCode
}

func cmdCheck(args []string) int {
	pathFlag, rest := splitConfig(args)
	fs := newFlagSet("check")
	if err := parseFlexible(fs, rest, map[string]bool{}); err != nil {
		return 2
	}
	path := resolveConfig(pathFlag)
	cfg, err := loadConfig(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 1
	}
	ep, err := cfg.ActiveEndpoint()
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 1
	}

	fmt.Printf("OK %s\n\n", absPath(path))
	fmt.Printf("listen            : %s\n", cfg.Listen)
	fmt.Printf("admin_listen      : %s\n", cfg.AdminListen)
	fmt.Printf("active_upstream   : %s (%s, credentials: %t)\n", cfg.ActiveUpstream, ep.String(), ep.HasAuth())
	if cfg.Auth.Username == "" {
		fmt.Println("auth              : any username")
	} else {
		fmt.Printf("auth              : username %q\n", cfg.Auth.Username)
	}
	fmt.Printf("timeouts          : dial %s, header %s, idle %s\n",
		cfg.Timeouts.Dial.Value(), cfg.Timeouts.Header.Value(), cfg.Timeouts.Idle.Value())
	fmt.Printf("log level         : %s\n", cfg.Log.Level)
	fmt.Println("\nupstreams:")
	names := make([]string, 0, len(cfg.Upstreams))
	for name := range cfg.Upstreams {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		up := cfg.Upstreams[name]
		u, err := up.Endpoint()
		marker := " "
		if name == cfg.ActiveUpstream {
			marker = "*"
		}
		if err != nil {
			fmt.Printf(" %s %-12s %s\n", marker, name, "invalid: "+err.Error())
			continue
		}
		fmt.Printf(" %s %-12s %s (credentials: %t)\n", marker, name, u.String(), u.HasAuth())
	}
	warnings := cfg.Warnings()
	if len(warnings) > 0 {
		fmt.Println()
		printWarnings(os.Stdout, *cfg)
	}
	return 0
}

func absPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return abs
}
