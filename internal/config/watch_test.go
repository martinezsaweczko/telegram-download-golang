package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
)

func TestLoadWatch(t *testing.T) {
	cfg, err := config.Load(nil, getenvFrom(requiredEnv(t)))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	want := config.WatchConfig{Enabled: true, GapCooldown: 10 * time.Minute, GapGlobalInterval: time.Minute, GapMaxMessages: 5000,
		ChannelCacheTTL: 30 * time.Second, ChannelDocsPerHour: 200}
	if cfg.Watch != want {
		t.Errorf("Watch defaults = %+v, want %+v", cfg.Watch, want)
	}

	env := requiredEnv(t)
	env["APP_WATCH_ENABLED"] = "false"
	env["APP_WATCH_GAP_COOLDOWN"] = "30m"
	env["APP_WATCH_GAP_MAX_MESSAGES"] = "200"
	env["APP_WATCH_CHANNEL_CACHE_TTL"] = "5s"
	env["APP_WATCH_GAP_GLOBAL_INTERVAL"] = "2m"
	env["APP_WATCH_CHANNEL_DOCS_PER_HOUR"] = "50"
	cfg, err = config.Load([]string{"-watch-gap-max-messages=300"}, getenvFrom(env))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	want = config.WatchConfig{Enabled: false, GapCooldown: 30 * time.Minute, GapGlobalInterval: 2 * time.Minute, GapMaxMessages: 300,
		ChannelCacheTTL: 5 * time.Second, ChannelDocsPerHour: 50}
	if cfg.Watch != want {
		t.Errorf("Watch = %+v, want %+v (flag > env)", cfg.Watch, want)
	}
}

func TestLoadRejectsInvalidWatch(t *testing.T) {
	tests := []struct{ name, key, value, want string }{
		{"enabled not a bool", "APP_WATCH_ENABLED", "maybe", "APP_WATCH_ENABLED"},
		{"cooldown too short", "APP_WATCH_GAP_COOLDOWN", "10s", "gap cooldown"},
		{"cooldown too long", "APP_WATCH_GAP_COOLDOWN", "25h", "gap cooldown"},
		{"max messages 0", "APP_WATCH_GAP_MAX_MESSAGES", "0", "gap max messages"},
		{"max messages too many", "APP_WATCH_GAP_MAX_MESSAGES", "100001", "gap max messages"},
		{"cache TTL 0", "APP_WATCH_CHANNEL_CACHE_TTL", "0s", "channel cache TTL"},
		{"cache TTL too long", "APP_WATCH_CHANNEL_CACHE_TTL", "11m", "channel cache TTL"},
		{"global interval too short", "APP_WATCH_GAP_GLOBAL_INTERVAL", "5s", "gap global interval"},
		{"global interval too long", "APP_WATCH_GAP_GLOBAL_INTERVAL", "25h", "gap global interval"},
		{"docs per hour 0", "APP_WATCH_CHANNEL_DOCS_PER_HOUR", "0", "channel docs per hour"},
		{"docs per hour too many", "APP_WATCH_CHANNEL_DOCS_PER_HOUR", "10001", "channel docs per hour"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := requiredEnv(t)
			env[tt.key] = tt.value
			_, err := config.Load(nil, getenvFrom(env))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load() error = %v, want one mentioning %q", err, tt.want)
			}
		})
	}
}
