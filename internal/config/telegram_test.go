package config_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
)

const (
	testAPIHash = "0123456789abcdef0123456789abcdef"
	testPhone   = "+34 600 11-22-33"
	// testPhoneNormalized is testPhone without separators.
	testPhoneNormalized = "+34600112233"
)

func TestLoadTelegramDefaults(t *testing.T) {
	cfg, err := config.Load(nil, getenvFrom(requiredEnv(t)))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	tg := cfg.Telegram
	checks := []struct {
		name string
		got  any
		want any
	}{
		{"api id", tg.APIID, 12345},
		{"api hash", tg.APIHash.Reveal(), testAPIHash},
		{"phone normalized", tg.Phone.Reveal(), testPhoneNormalized},
		{"start timeout", tg.StartTimeout, config.DefaultTelegramStartTimeout},
		{"code expiry", tg.LoginCodeExpiry, config.DefaultTelegramLoginCodeExpiry},
		{"code interval", tg.LoginCodeInterval, config.DefaultTelegramLoginCodeInterval},
		{"max attempts", tg.LoginMaxAttempts, config.DefaultTelegramLoginMaxAttempts},
		{"code requests per hour", tg.LoginCodeRequestsPerHour, config.DefaultTelegramLoginCodeRequestsPerHour},
		{"code requests per day", tg.LoginCodeRequestsPerDay, config.DefaultTelegramLoginCodeRequestsPerDay},
		{"wrong guesses per day", tg.LoginWrongGuessesPerDay, config.DefaultTelegramLoginWrongGuessesPerDay},
		{"auth check interval", tg.AuthCheckInterval, config.DefaultTelegramAuthCheckInterval},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if !regexp.MustCompile(`^acct-[0-9a-f]{32}$`).MatchString(tg.AccountKey) {
		t.Errorf("derived account key = %q, want acct-<32 hex>", tg.AccountKey)
	}
}

func TestTelegramAccountKeyDerivation(t *testing.T) {
	base := requiredEnv(t)
	load := func(t *testing.T, extra map[string]string) string {
		t.Helper()
		cfg, err := config.Load(nil, getenvFrom(withEnv(base, extra)))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		return cfg.Telegram.AccountKey
	}

	key := load(t, nil)
	if again := load(t, nil); again != key {
		t.Errorf("account key not stable: %q then %q", key, again)
	}
	// Formatting of the phone does not matter, the number does.
	if same := load(t, map[string]string{"APP_TELEGRAM_PHONE": testPhoneNormalized}); same != key {
		t.Errorf("account key depends on phone formatting: %q vs %q", same, key)
	}
	if other := load(t, map[string]string{"APP_TELEGRAM_PHONE": "+34600112234"}); other == key {
		t.Errorf("other phone: account key unchanged %q", other)
	}
	// The application credentials do not name the account: rotating the
	// api_hash, or changing the api_id, keeps the session row and the lock.
	for name, extra := range map[string]map[string]string{
		"other api id": {"APP_TELEGRAM_API_ID": "54321"},
		"other hash":   {"APP_TELEGRAM_API_HASH": strings.Repeat("f", 32)},
	} {
		if other := load(t, extra); other != key {
			t.Errorf("%s: account key changed from %q to %q", name, key, other)
		}
	}
	// SHA-256 of a fixed label and the normalized phone.
	sum := sha256.Sum256([]byte("telegram-download-golang/account:" + testPhoneNormalized))
	if want := "acct-" + hex.EncodeToString(sum[:])[:32]; key != want {
		t.Errorf("account key = %q, want %q", key, want)
	}
	// The key never contains the phone digits.
	if strings.Contains(key, "600112233") {
		t.Errorf("account key %q contains the phone number", key)
	}
	if got := load(t, map[string]string{"APP_TELEGRAM_ACCOUNT_KEY": "owner.main-1"}); got != "owner.main-1" {
		t.Errorf("explicit account key = %q, want owner.main-1", got)
	}
}

func TestLoadTelegramSecretsFromFiles(t *testing.T) {
	hashFile := writeFile(t, "hash", testAPIHash+"\n")
	phoneFile := writeFile(t, "phone", testPhone+"\n")
	env := without(requiredEnv(t), "APP_TELEGRAM_API_HASH", "APP_TELEGRAM_PHONE")
	env = withEnv(env, map[string]string{
		"APP_TELEGRAM_API_HASH_FILE": hashFile,
		"APP_TELEGRAM_PHONE_FILE":    phoneFile,
	})
	cfg, err := config.Load(nil, getenvFrom(env))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Telegram.APIHash.Reveal() != testAPIHash || cfg.Telegram.Phone.Reveal() != testPhoneNormalized {
		t.Errorf("secrets from files = %q / %q", cfg.Telegram.APIHash.Reveal(), cfg.Telegram.Phone.Reveal())
	}

	if err := os.Chmod(phoneFile, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(nil, getenvFrom(env))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if all := strings.Join(cfg.Warnings, "\n"); !strings.Contains(all, phoneFile) || strings.Contains(all, "600112233") {
		t.Errorf("Warnings = %v, want one naming the phone file without its content", cfg.Warnings)
	}
}

func TestLoadTelegramSettingsFromFlags(t *testing.T) {
	cfg, err := config.Load([]string{
		"-telegram-start-timeout", "30s",
		"-telegram-login-code-expiry", "2m",
		"-telegram-login-code-interval", "90s",
		"-telegram-login-max-attempts", "3",
		"-telegram-login-code-requests-per-hour", "2",
		"-telegram-login-code-requests-per-day", "4",
		"-telegram-login-wrong-guesses-per-day", "6",
		"-telegram-auth-check-interval", "5m",
	}, getenvFrom(requiredEnv(t)))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	tg := cfg.Telegram
	if tg.StartTimeout != 30*time.Second || tg.LoginCodeExpiry != 2*time.Minute ||
		tg.LoginCodeInterval != 90*time.Second || tg.LoginMaxAttempts != 3 ||
		tg.LoginCodeRequestsPerHour != 2 || tg.LoginCodeRequestsPerDay != 4 ||
		tg.LoginWrongGuessesPerDay != 6 || tg.AuthCheckInterval != 5*time.Minute {
		t.Errorf("Telegram config = %+v", tg)
	}
}

func TestLoadRejectsInvalidTelegramConfiguration(t *testing.T) {
	base := requiredEnv(t)
	hashFile := writeFile(t, "hash", testAPIHash)
	phoneFile := writeFile(t, "phone", testPhone)
	badPhone := "0034-600-SECRET"

	tests := []struct {
		name    string
		args    []string
		env     map[string]string
		unset   []string
		wantErr string
	}{
		{name: "missing api id", unset: []string{"APP_TELEGRAM_API_ID"}, wantErr: "api_id is required"},
		{name: "negative api id", env: map[string]string{"APP_TELEGRAM_API_ID": "-4"}, wantErr: "api_id is required"},
		{name: "missing api hash", unset: []string{"APP_TELEGRAM_API_HASH"}, wantErr: "api_hash is required"},
		{name: "short api hash", env: map[string]string{"APP_TELEGRAM_API_HASH": "abc123"}, wantErr: "32 hexadecimal"},
		{name: "api hash value and file", env: map[string]string{"APP_TELEGRAM_API_HASH_FILE": hashFile}, wantErr: "only one of -telegram-api-hash and -telegram-api-hash-file"},
		{name: "missing api hash file", unset: []string{"APP_TELEGRAM_API_HASH"}, env: map[string]string{"APP_TELEGRAM_API_HASH_FILE": "/does/not/exist"}, wantErr: "Telegram api_hash file"},
		{name: "missing phone", unset: []string{"APP_TELEGRAM_PHONE"}, wantErr: "phone number is required"},
		{name: "phone without plus", env: map[string]string{"APP_TELEGRAM_PHONE": badPhone}, wantErr: "international format"},
		{name: "phone too short", env: map[string]string{"APP_TELEGRAM_PHONE": "+12345"}, wantErr: "international format"},
		{name: "phone value and file", env: map[string]string{"APP_TELEGRAM_PHONE_FILE": phoneFile}, wantErr: "only one of -telegram-phone and -telegram-phone-file"},
		{name: "account key with space", env: map[string]string{"APP_TELEGRAM_ACCOUNT_KEY": "my key"}, wantErr: "account key"},
		{name: "account key too long", env: map[string]string{"APP_TELEGRAM_ACCOUNT_KEY": strings.Repeat("a", 65)}, wantErr: "account key"},
		{name: "zero start timeout", args: []string{"-telegram-start-timeout", "0s"}, wantErr: "start timeout"},
		{name: "zero code expiry", args: []string{"-telegram-login-code-expiry", "0s"}, wantErr: "code expiry"},
		{name: "zero code interval", args: []string{"-telegram-login-code-interval", "0s"}, wantErr: "code interval"},
		{name: "zero attempts", args: []string{"-telegram-login-max-attempts", "0"}, wantErr: "max attempts"},
		{name: "zero code requests per hour", args: []string{"-telegram-login-code-requests-per-hour", "0"}, wantErr: "code requests per hour"},
		{name: "daily code cap below hourly", args: []string{"-telegram-login-code-requests-per-day", "4"}, wantErr: "code requests per day"},
		{name: "zero wrong guesses per day", args: []string{"-telegram-login-wrong-guesses-per-day", "0"}, wantErr: "wrong guesses per day"},
		{name: "zero auth check interval", args: []string{"-telegram-auth-check-interval", "0s"}, wantErr: "auth check interval"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := withEnv(without(base, tt.unset...), tt.env)
			_, err := config.Load(tt.args, getenvFrom(env))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Load() error = %v, want it to contain %q", err, tt.wantErr)
			}
			for _, secret := range []string{testAPIHash, "600112233", "SECRET", "abc123"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("Load() error %q leaks a secret", err)
				}
			}
		})
	}
}

func TestTelegramSecretsAreRedacted(t *testing.T) {
	cfg, err := config.Load(nil, getenvFrom(requiredEnv(t)))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("cfg", "telegram", cfg.Telegram)
	for name, out := range map[string]string{
		"%+v":  fmt.Sprintf("%+v", *cfg),
		"%#v":  fmt.Sprintf("%#v", cfg.Telegram),
		"slog": logged.String(),
	} {
		for _, secret := range []string{testAPIHash, "600112233"} {
			if strings.Contains(out, secret) {
				t.Errorf("%s output leaks a secret: %s", name, out)
			}
		}
	}
}
