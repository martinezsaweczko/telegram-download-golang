package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
)

func noEnv(string) (string, bool) { return "", false }

// writeKeyPair writes a fresh RSA key pair to dir and returns the paths.
func writeKeyPair(t *testing.T, dir string) (priv, pub string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	priv, pub = filepath.Join(dir, "private.pem"), filepath.Join(dir, "public.pem")
	if err := os.WriteFile(priv, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatalf("write private key: %v", err)
	}
	if err := os.WriteFile(pub, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o600); err != nil {
		t.Fatalf("write public key: %v", err)
	}
	return priv, pub
}

// freePort returns a port that was free a moment ago. The configuration
// rejects port 0, and this test never connects to the server, so the small
// window in which another process could take the port is acceptable.
func freePort(t *testing.T) int {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// Test-only credentials: never real ones.
const (
	testAPIHash = "0123456789abcdef0123456789abcdef"
	testPhone   = "+34600112233"
	testKey     = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=" // base64 of 32 bytes
)

// baseEnv returns every required setting with throwaway values; the DSN
// points at a closed loopback port, so nothing real is ever contacted.
func baseEnv(t *testing.T, dir string) map[string]string {
	t.Helper()
	priv, pub := writeKeyPair(t, dir)
	return map[string]string{
		"APP_ADDRESS":              "127.0.0.1",
		"APP_PORT":                 strconv.Itoa(freePort(t)),
		"APP_LOG_FILE_PATH":        filepath.Join(dir, "app.log"),
		"APP_METRICS_PATH":         "",
		"APP_JWT_PRIVATE_KEY_PATH": priv,
		"APP_JWT_PUBLIC_KEY_PATH":  pub,
		"APP_MYSQL_DSN":            "app:pw@tcp(127.0.0.1:" + strconv.Itoa(freePort(t)) + ")/telegram",
		"APP_SESSION_KEY":          testKey,
		"APP_TELEGRAM_API_ID":      "12345",
		"APP_TELEGRAM_API_HASH":    testAPIHash,
		"APP_TELEGRAM_PHONE":       testPhone,
	}
}

func lookupFrom(env map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := env[k]; return v, ok }
}

// TestRunServesUntilSIGTERM boots the binary wiring, with fake MySQL, lock
// and Telegram client, on an ephemeral port and checks that SIGTERM triggers
// a clean shutdown in order with exit code 0.
func TestRunServesUntilSIGTERM(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the full application")
	}
	dir := t.TempDir()
	env := baseEnv(t, dir)
	logFile := env["APP_LOG_FILE_PATH"]
	f := newFakeDeps()

	done := make(chan int, 1)
	var stderr strings.Builder
	go func() { done <- runWith(context.Background(), nil, lookupFrom(env), io.Discard, &stderr, f.deps()) }()

	// SIGTERM is only safe once run has installed its signal handler, which
	// happens before the server logs that it started.
	select {
	case <-f.started:
	case code := <-done:
		t.Fatalf("run() exited early with %d: %s", code, stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatal("server did not start")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("run() = %d after SIGTERM, want 0 (stderr %q)", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run() did not return after SIGTERM")
	}
	want := []string{
		"mysql.open", "lock.acquire", "telegram.new", "telegram.start", "downloads.new", "downloads.start",
		"catalog.new", "backfill.start",
		"backfill.shutdown", "downloads.shutdown", "telegram.shutdown", "lock.release",
	}
	if got := f.ev.get(); !slices.Equal(got, want) {
		t.Errorf("lifecycle = %v, want %v", got, want)
	}
	logged, _ := os.ReadFile(logFile)
	cfg, err := config.Load(nil, lookupFrom(env))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logged), accountKeyPrefix(cfg.Telegram.AccountKey)) {
		t.Errorf("log lacks the account key prefix:\n%s", logged)
	}
	for _, secret := range []string{testAPIHash, testPhone, "600112233", testKey, cfg.Telegram.AccountKey} {
		if strings.Contains(string(logged), secret) {
			t.Errorf("log leaks a secret %q", secret)
		}
	}
}

// TestRunServesMetricsOnTheMetricsPort boots the wiring with a separate
// metrics port and checks that metrics are served there only.
func TestRunServesMetricsOnTheMetricsPort(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the full application")
	}
	env := baseEnv(t, t.TempDir())
	env["APP_METRICS_PATH"] = "/metrics"
	env["APP_METRICS_PORT"] = strconv.Itoa(freePort(t))
	f := newFakeDeps()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	var stderr strings.Builder
	go func() { done <- runWith(ctx, nil, lookupFrom(env), io.Discard, &stderr, f.deps()) }()
	t.Cleanup(func() {
		cancel()
		if code := <-done; code != 0 {
			t.Errorf("run() = %d, want 0 (stderr %q)", code, stderr.String())
		}
	})
	select {
	case <-f.started:
	case code := <-done:
		done <- code
		t.Fatalf("run() exited early with %d: %s", code, stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatal("server did not start")
	}

	api := "http://127.0.0.1:" + env["APP_PORT"]
	metrics := "http://127.0.0.1:" + env["APP_METRICS_PORT"]
	tests := []struct {
		url  string
		want int
	}{
		{metrics + "/metrics", http.StatusOK},
		{api + "/metrics", http.StatusNotFound},
		{metrics + "/livez", http.StatusNotFound},
		{metrics + "/api/v1/version", http.StatusNotFound},
		{api + "/livez", http.StatusOK},
	}
	client := &http.Client{Timeout: 5 * time.Second}
	for _, tt := range tests {
		resp, err := client.Get(tt.url)
		if err != nil {
			t.Errorf("GET %s: %v", tt.url, err)
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tt.want {
			t.Errorf("GET %s = %d, want %d", tt.url, resp.StatusCode, tt.want)
		}
	}
}

func TestRunWithLockHeldNeverCreatesTheClient(t *testing.T) {
	dir := t.TempDir()
	env := baseEnv(t, dir)
	f := newFakeDeps()
	f.lockErr = errors.New("instance lock is held by another session")

	var stderr strings.Builder
	if code := runWith(context.Background(), nil, lookupFrom(env), io.Discard, &stderr, f.deps()); code != 1 {
		t.Fatalf("runWith() = %d, want 1", code)
	}
	if got, want := f.ev.get(), []string{"mysql.open", "lock.acquire"}; !slices.Equal(got, want) {
		t.Errorf("lifecycle = %v, want %v", got, want)
	}
	logged, _ := os.ReadFile(env["APP_LOG_FILE_PATH"])
	if !strings.Contains(string(logged), "held by another session") {
		t.Errorf("log does not explain the failure:\n%s", logged)
	}
}

// TestRunMySQLFailureHidesSecrets points the DSN at a closed loopback port:
// startup must fail, log only host, port and database, and never print the
// password or the session key.
func TestRunMySQLFailureHidesSecrets(t *testing.T) {
	const password = "Very-S3cret-Pw"
	const sessionKey = testKey
	dir := t.TempDir()
	base := baseEnv(t, dir)
	logFile := base["APP_LOG_FILE_PATH"]
	// A 0644 key file loads, with a warning that names it but not its content.
	keyFile := filepath.Join(dir, "session.key")
	if err := os.WriteFile(keyFile, []byte(sessionKey+"\n"), 0o644); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	port := strconv.Itoa(freePort(t))
	env := base
	env["APP_MYSQL_DSN"] = "app:" + password + "@tcp(127.0.0.1:" + port + ")/telegram"
	env["APP_SESSION_KEY_FILE"] = keyFile
	env["APP_MYSQL_CONNECT_TIMEOUT"] = "5s"
	delete(env, "APP_SESSION_KEY")
	lookup := lookupFrom(env)

	var stdout, stderr strings.Builder
	if code := run(nil, lookup, &stdout, &stderr); code != 1 {
		t.Fatalf("run() = %d, want 1 (stderr %q)", code, stderr.String())
	}
	logged, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	for _, want := range []string{`"mysql_host":"127.0.0.1"`, `"mysql_port":"` + port + `"`, `"mysql_database":"telegram"`, "MySQL", "Configuration warning", keyFile} {
		if !strings.Contains(string(logged), want) {
			t.Errorf("log does not contain %s:\n%s", want, logged)
		}
	}
	for name, out := range map[string]string{"log": string(logged), "stdout": stdout.String(), "stderr": stderr.String()} {
		for _, secret := range []string{password, sessionKey, testAPIHash, testPhone, "600112233"} {
			if strings.Contains(out, secret) {
				t.Errorf("%s leaks a secret:\n%s", name, out)
			}
		}
	}
}

func TestRunExitCodes(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "help prints usage", args: []string{"-h"}, wantCode: 0, wantStdout: "APP_PORT"},
		{name: "unknown flag", args: []string{"-nope"}, wantCode: 1, wantStderr: "Configuration error"},
		{name: "missing key files", args: []string{"-jwt-public-key-path", "/does/not/exist.pem"}, wantCode: 1, wantStderr: "public key"},
		{name: "help lists MySQL settings", args: []string{"-h"}, wantCode: 0, wantStdout: "APP_MYSQL_DSN_FILE"},
		{name: "DSN without session key", args: []string{"-mysql-dsn", "app:pw@tcp(db:3306)/tg"}, wantCode: 1, wantStderr: "session key is required"},
		{name: "MySQL is required", wantCode: 1, wantStderr: "MySQL DSN is required"},
		{name: "Telegram credentials are required", wantCode: 1, wantStderr: "api_id is required"},
		{name: "help lists Telegram settings", args: []string{"-h"}, wantCode: 0, wantStdout: "APP_TELEGRAM_PHONE_FILE"},
		{name: "help lists the auth switch", args: []string{"-h"}, wantCode: 0, wantStdout: "APP_AUTH_DISABLED"},
		{name: "auth disabled with dev token endpoint", args: []string{"-auth-disabled", "-jwt-dev-token-endpoint"}, wantCode: 1, wantStderr: "-auth-disabled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			if code := run(tt.args, noEnv, &stdout, &stderr); code != tt.wantCode {
				t.Fatalf("run() = %d, want %d (stderr %q)", code, tt.wantCode, stderr.String())
			}
			if !strings.Contains(stdout.String(), tt.wantStdout) {
				t.Errorf("stdout = %q, want it to contain %q", stdout.String(), tt.wantStdout)
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

// TestRunWithAuthDisabledNeedsNoKeys boots the binary wiring with
// authentication disabled and no key files: a protected route answers
// without a token and the startup warning is logged.
func TestRunWithAuthDisabledNeedsNoKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the full application")
	}
	dir := t.TempDir()
	env := baseEnv(t, dir)
	env["APP_JWT_PRIVATE_KEY_PATH"] = filepath.Join(dir, "missing", "private.pem")
	env["APP_JWT_PUBLIC_KEY_PATH"] = filepath.Join(dir, "missing", "public.pem")
	env["APP_AUTH_DISABLED"] = "true"
	f := newFakeDeps()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	var stderr strings.Builder
	go func() { done <- runWith(ctx, nil, lookupFrom(env), io.Discard, &stderr, f.deps()) }()

	select {
	case <-f.started:
	case code := <-done:
		t.Fatalf("run() exited early with %d: %s", code, stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatal("server did not start")
	}

	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + env["APP_PORT"] + "/api/v1/telegram/status")
	if err != nil {
		t.Fatalf("GET status: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /api/v1/telegram/status without a token = %d, want 200", resp.StatusCode)
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("run() = %d after cancel, want 0 (stderr %q)", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run() did not return after cancel")
	}
	logged, _ := os.ReadFile(env["APP_LOG_FILE_PATH"])
	if !strings.Contains(string(logged), `"level":"WARN","msg":"Authentication disabled`) {
		t.Errorf("log lacks the auth-disabled warning:\n%s", logged)
	}
}
