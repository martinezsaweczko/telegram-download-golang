package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
)

func TestLoadBackfill(t *testing.T) {
	cfg, err := config.Load(nil, getenvFrom(requiredEnv(t)))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Backfill != (config.BackfillConfig{PageSize: 100, PageDelay: time.Second, BreakerFailures: 5, MaxJobFailures: 10, Cooldown: time.Hour}) {
		t.Errorf("Backfill defaults = %+v", cfg.Backfill)
	}
	if cfg.Channels != (config.ChannelsConfig{DialogsCacheTTL: time.Minute, ResolvesPerHour: 20, MaxChannels: 100}) {
		t.Errorf("Channels defaults = %+v", cfg.Channels)
	}

	env := requiredEnv(t)
	env["APP_BACKFILL_PAGE_SIZE"] = "50"
	env["APP_BACKFILL_PAGE_DELAY"] = "5s"
	env["APP_BACKFILL_BREAKER_FAILURES"] = "9"
	env["APP_BACKFILL_MAX_JOB_FAILURES"] = "3"
	env["APP_BACKFILL_COOLDOWN"] = "2h"
	env["APP_DIALOGS_CACHE_TTL"] = "30s"
	env["APP_CHANNEL_RESOLVES_PER_HOUR"] = "5"
	env["APP_MAX_CHANNELS"] = "7"
	cfg, err = config.Load([]string{"-backfill-page-size=20", "-max-channels=8"}, getenvFrom(env))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Backfill != (config.BackfillConfig{PageSize: 20, PageDelay: 5 * time.Second, BreakerFailures: 9, MaxJobFailures: 3, Cooldown: 2 * time.Hour}) {
		t.Errorf("Backfill = %+v (flag > env)", cfg.Backfill)
	}
	if cfg.Channels != (config.ChannelsConfig{DialogsCacheTTL: 30 * time.Second, ResolvesPerHour: 5, MaxChannels: 8}) {
		t.Errorf("Channels = %+v (flag > env)", cfg.Channels)
	}
}

func TestLoadRejectsInvalidBackfill(t *testing.T) {
	tests := []struct{ name, key, value, want string }{
		{"page size 0", "APP_BACKFILL_PAGE_SIZE", "0", "page size"},
		{"page size 101", "APP_BACKFILL_PAGE_SIZE", "101", "page size"},
		{"delay too short", "APP_BACKFILL_PAGE_DELAY", "10ms", "page delay"},
		{"delay zero", "APP_BACKFILL_PAGE_DELAY", "0s", "page delay"},
		{"delay too long", "APP_BACKFILL_PAGE_DELAY", "2h", "page delay"},
		{"breaker 0", "APP_BACKFILL_BREAKER_FAILURES", "0", "breaker failures"},
		{"breaker 1001", "APP_BACKFILL_BREAKER_FAILURES", "1001", "breaker failures"},
		{"job failures 0", "APP_BACKFILL_MAX_JOB_FAILURES", "0", "max job failures"},
		{"cooldown too short", "APP_BACKFILL_COOLDOWN", "10s", "cooldown"},
		{"cooldown too long", "APP_BACKFILL_COOLDOWN", "200h", "cooldown"},
		{"dialogs TTL 0", "APP_DIALOGS_CACHE_TTL", "0s", "dialogs cache TTL"},
		{"dialogs TTL 2h", "APP_DIALOGS_CACHE_TTL", "2h", "dialogs cache TTL"},
		{"resolves 0", "APP_CHANNEL_RESOLVES_PER_HOUR", "0", "resolves per hour"},
		{"resolves 201", "APP_CHANNEL_RESOLVES_PER_HOUR", "201", "resolves per hour"},
		{"max channels 0", "APP_MAX_CHANNELS", "0", "max channels"},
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
