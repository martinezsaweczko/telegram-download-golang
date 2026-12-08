package config_test

import (
	"strings"
	"testing"

	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
)

func TestLoadStorageDefaults(t *testing.T) {
	cfg, err := config.Load(nil, getenvFrom(requiredEnv(t)))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	want := config.StorageConfig{
		Root:                       "/data/downloads",
		MaxFileBytes:               2 << 30,
		MinFreeBytes:               1 << 30,
		EvictThresholdPercent:      90,
		EvictMaxFilesPerRun:        1000,
		ReconcileMaxMissingPercent: 20,
		ReconcileMinMissing:        10,
	}
	if cfg.Storage != want {
		t.Errorf("Storage = %+v, want %+v", cfg.Storage, want)
	}
	if cfg.Download != (config.DownloadConfig{Threads: 2, MaxAttempts: 5, BreakerFailures: 5}) {
		t.Errorf("Download = %+v", cfg.Download)
	}
}

func TestLoadStorageFromEnvironmentAndFlags(t *testing.T) {
	env := requiredEnv(t)
	env["APP_STORAGE_ROOT"] = "/mnt/ceph/tg"
	env["APP_STORAGE_INIT_ROOT"] = "true"
	env["APP_STORAGE_MAX_FILE_BYTES"] = "1000"
	env["APP_STORAGE_MIN_FREE_BYTES"] = "0"
	env["APP_STORAGE_EVICT_THRESHOLD_PERCENT"] = "80"
	env["APP_DOWNLOAD_THREADS"] = "1"
	env["APP_DOWNLOAD_MAX_ATTEMPTS"] = "9"
	env["APP_DOWNLOAD_BREAKER_FAILURES"] = "3"
	env["APP_STORAGE_CAPACITY_BYTES"] = "5000"
	env["APP_STORAGE_EVICT_MAX_BYTES_PER_RUN"] = "700"
	env["APP_STORAGE_EVICT_MAX_FILES_PER_RUN"] = "7"
	env["APP_STORAGE_RECONCILE_MAX_MISSING_PERCENT"] = "50"
	env["APP_STORAGE_ALLOW_MASS_RECONCILE"] = "true"
	env["APP_STORAGE_RECONCILE_MIN_MISSING"] = "4"
	cfg, err := config.Load([]string{"-download-threads=4", "-storage-evict-threshold-percent=99", "-storage-evict-max-files-per-run=8"}, getenvFrom(env))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	want := config.StorageConfig{
		Root: "/mnt/ceph/tg", InitRoot: true, MaxFileBytes: 1000, MinFreeBytes: 0, EvictThresholdPercent: 99,
		CapacityBytes: 5000, EvictMaxBytesPerRun: 700, EvictMaxFilesPerRun: 8, ReconcileMaxMissingPercent: 50, ReconcileMinMissing: 4, AllowMassReconcile: true,
	}
	if cfg.Storage != want {
		t.Errorf("Storage = %+v, want %+v", cfg.Storage, want)
	}
	if cfg.Download != (config.DownloadConfig{Threads: 4, MaxAttempts: 9, BreakerFailures: 3}) {
		t.Errorf("Download = %+v", cfg.Download)
	}
}

func TestLoadRejectsInvalidStorageConfiguration(t *testing.T) {
	tests := []struct {
		name, key, value, want string
	}{
		{"relative root", "APP_STORAGE_ROOT", "data", "storage root"},
		{"empty root", "APP_STORAGE_ROOT", "", "storage root"},
		{"filesystem root", "APP_STORAGE_ROOT", "/", "storage root"},
		{"unclean root", "APP_STORAGE_ROOT", "/data/../etc", "storage root"},
		{"zero max file", "APP_STORAGE_MAX_FILE_BYTES", "0", "max file bytes"},
		{"negative min free", "APP_STORAGE_MIN_FREE_BYTES", "-1", "min free bytes"},
		{"threshold 0", "APP_STORAGE_EVICT_THRESHOLD_PERCENT", "0", "threshold"},
		{"threshold 100", "APP_STORAGE_EVICT_THRESHOLD_PERCENT", "100", "threshold"},
		{"threads 0", "APP_DOWNLOAD_THREADS", "0", "download threads"},
		{"threads 5", "APP_DOWNLOAD_THREADS", "5", "download threads"},
		{"attempts 0", "APP_DOWNLOAD_MAX_ATTEMPTS", "0", "max attempts"},
		{"attempts 101", "APP_DOWNLOAD_MAX_ATTEMPTS", "101", "max attempts"},
		{"breaker 0", "APP_DOWNLOAD_BREAKER_FAILURES", "0", "breaker failures"},
		{"breaker 1001", "APP_DOWNLOAD_BREAKER_FAILURES", "1001", "breaker failures"},
		{"negative capacity", "APP_STORAGE_CAPACITY_BYTES", "-1", "capacity bytes"},
		{"negative evict bytes", "APP_STORAGE_EVICT_MAX_BYTES_PER_RUN", "-1", "evict max bytes"},
		{"evict files 0", "APP_STORAGE_EVICT_MAX_FILES_PER_RUN", "0", "evict max files"},
		{"min missing 0", "APP_STORAGE_RECONCILE_MIN_MISSING", "0", "reconcile min missing"},
		{"missing percent 0", "APP_STORAGE_RECONCILE_MAX_MISSING_PERCENT", "0", "reconcile max missing"},
		{"missing percent 101", "APP_STORAGE_RECONCILE_MAX_MISSING_PERCENT", "101", "reconcile max missing"},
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
