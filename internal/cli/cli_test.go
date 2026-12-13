package cli_test

import (
	"os"
	"path/filepath"
	"testing"

	"cloakrelay/internal/cli"
	"cloakrelay/internal/config"
)

func writeTestConfig(t *testing.T) string {
	t.Helper()
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:31080"
	cfg.AdminListen = "127.0.0.1:31081"
	cfg.AdminToken = "0123456789abcdef0123456789abcdef"
	cfg.Auth = config.Auth{Username: "team", Password: "shared-secret"}
	cfg.Upstreams = map[string]config.Upstream{"direct": {Type: "direct"}}
	cfg.ActiveUpstream = "direct"
	cfg.Normalize()
	data, err := config.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path
}

func TestConfigFlagAcceptedBeforeAndAfterCommand(t *testing.T) {
	path := writeTestConfig(t)
	cases := [][]string{
		{"--config", path, "check"},
		{"-c", path, "check"},
		{"check", "--config", path},
		{"check", "-c", path},
		{"--config=" + path, "check"},
	}
	for _, args := range cases {
		if code := cli.Run(args, "test"); code != 0 {
			t.Fatalf("%v returned %d, want 0", args, code)
		}
	}
}

func TestConfigFlagMissingValue(t *testing.T) {
	if code := cli.Run([]string{"--config"}, "test"); code != 2 {
		t.Fatalf("missing config value returned %d, want 2", code)
	}
}
