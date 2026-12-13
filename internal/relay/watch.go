package relay

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"os"
	"time"
)

// WatchFile polls path for content changes and calls onChange with a short
// debounce. Polling is used instead of platform-specific file notifications so
// the same code works on Windows, Linux and macOS. The initial file content is
// recorded without firing, so starting the watcher never causes a reload.
func WatchFile(ctx context.Context, path string, interval time.Duration, onChange func() error, log *slog.Logger) {
	if interval <= 0 {
		interval = 500 * time.Millisecond
	}
	var (
		last    [32]byte
		hasLast bool
	)
	if data, err := os.ReadFile(path); err == nil {
		last = sha256.Sum256(data)
		hasLast = true
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	lastErr := ""

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		data, err := os.ReadFile(path)
		if err != nil {
			if msg := err.Error(); msg != lastErr {
				log.Warn("config watch cannot read file", "path", path, "error", err)
				lastErr = msg
			}
			continue
		}
		lastErr = ""

		sum := sha256.Sum256(data)
		if hasLast && sum == last {
			continue
		}

		// Wait briefly and re-read so editors that write in multiple steps do
		// not trigger a reload against a half-written file.
		time.Sleep(250 * time.Millisecond)
		again, err := os.ReadFile(path)
		if err != nil || sha256.Sum256(again) != sum {
			continue
		}

		last, hasLast = sum, true
		if err := onChange(); err != nil {
			log.Error("config reload rejected; keeping previous configuration", "error", err)
		} else {
			log.Debug("config file change processed", "path", path)
		}
	}
}
