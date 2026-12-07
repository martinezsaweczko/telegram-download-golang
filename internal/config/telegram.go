package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Telegram defaults.
const (
	// DefaultTelegramStartTimeout bounds the first connection to Telegram at
	// startup. gotd reconnects forever on transient errors, so without a
	// bound a Telegram outage would hang startup.
	DefaultTelegramStartTimeout = time.Minute
	// DefaultTelegramLoginCodeExpiry is how long a requested login code (and
	// the 2FA step that follows it) stays usable.
	DefaultTelegramLoginCodeExpiry = 5 * time.Minute
	// DefaultTelegramLoginCodeInterval is the minimum time between two code
	// requests.
	DefaultTelegramLoginCodeInterval = time.Minute
	// DefaultTelegramLoginMaxAttempts is the number of wrong codes or
	// passwords accepted per requested code.
	DefaultTelegramLoginMaxAttempts = 5
	// DefaultTelegramLoginCodeRequestsPerHour and
	// DefaultTelegramLoginCodeRequestsPerDay cap code requests over rolling
	// windows, whatever the outcome.
	DefaultTelegramLoginCodeRequestsPerHour = 5
	DefaultTelegramLoginCodeRequestsPerDay  = 10
	// DefaultTelegramLoginWrongGuessesPerDay caps wrong codes and passwords
	// together over a rolling day.
	DefaultTelegramLoginWrongGuessesPerDay = 15
	// DefaultTelegramAuthCheckInterval is how often an authorized session
	// is checked with Telegram.
	DefaultTelegramAuthCheckInterval = 15 * time.Minute

	// accountKeyLabel prefixes the phone in the derived account key.
	accountKeyLabel = "telegram-download-golang/account:"

	// maxAccountKeyLen matches telegram_sessions.account_key.
	maxAccountKeyLen = 64
)

var (
	apiHashRe    = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
	accountKeyRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// TelegramConfig holds the Telegram application credentials, the account's
// phone number and the login limits.
type TelegramConfig struct {
	// APIID is the owner's api_id from https://my.telegram.org.
	APIID int
	// APIHash is the owner's api_hash. Secret.
	APIHash Secret
	// APIHashFile is a file holding the api_hash; it fills APIHash.
	APIHashFile string
	// Phone is the account's phone number in E.164 form (+ and digits).
	// Secret: it identifies the account and is never logged.
	Phone Secret
	// PhoneFile is a file holding the phone number; it fills Phone.
	PhoneFile string
	// AccountKey names the account in MySQL (session row and instance
	// lock). When not configured it is derived from the credentials; see
	// deriveAccountKey.
	AccountKey string
	// StartTimeout bounds the first connection at startup.
	StartTimeout time.Duration
	// LoginCodeExpiry is how long a requested code stays usable.
	LoginCodeExpiry time.Duration
	// LoginCodeInterval is the minimum time between code requests.
	LoginCodeInterval time.Duration
	// LoginMaxAttempts is the number of wrong codes accepted per requested
	// code, and separately of wrong passwords per 2FA step.
	LoginMaxAttempts int
	// LoginCodeRequestsPerHour and LoginCodeRequestsPerDay cap code
	// requests over rolling windows.
	LoginCodeRequestsPerHour int
	LoginCodeRequestsPerDay  int
	// LoginWrongGuessesPerDay caps wrong codes and passwords together over
	// a rolling day.
	LoginWrongGuessesPerDay int
	// AuthCheckInterval is how often an authorized session is checked.
	AuthCheckInterval time.Duration
}

// resolve reads the secret files, validates every setting, normalizes the
// phone and derives the account key when it is not set. Errors and warnings
// never contain secret values.
func (t *TelegramConfig) resolve() (warnings []string, err error) {
	var errs []error
	if t.APIID <= 0 {
		errs = append(errs, errors.New("api_id is required: set -telegram-api-id or APP_TELEGRAM_API_ID to the positive integer from https://my.telegram.org"))
	}

	hash, warning, err := secretValue(t.APIHash, t.APIHashFile, "-telegram-api-hash", "Telegram api_hash file")
	if warning != "" {
		warnings = append(warnings, warning)
	}
	switch {
	case err != nil:
		errs = append(errs, err)
	case hash == "":
		errs = append(errs, errors.New("api_hash is required: set -telegram-api-hash-file or APP_TELEGRAM_API_HASH_FILE (or -telegram-api-hash / APP_TELEGRAM_API_HASH)"))
	case !apiHashRe.MatchString(hash):
		errs = append(errs, errors.New("api_hash must be 32 hexadecimal characters"))
	default:
		t.APIHash = NewSecret(hash)
	}

	phone, warning, err := secretValue(t.Phone, t.PhoneFile, "-telegram-phone", "Telegram phone file")
	if warning != "" {
		warnings = append(warnings, warning)
	}
	switch {
	case err != nil:
		errs = append(errs, err)
	case phone == "":
		errs = append(errs, errors.New("telegram phone number is required: set -telegram-phone-file or APP_TELEGRAM_PHONE_FILE (or -telegram-phone / APP_TELEGRAM_PHONE)"))
	default:
		normalized, ok := normalizePhone(phone)
		if !ok {
			errs = append(errs, errors.New("telegram phone number must be in international format: + and 7 to 15 digits, e.g. +34600000000 (spaces, dashes and parentheses are ignored)"))
		} else {
			t.Phone = NewSecret(normalized)
		}
	}

	if t.AccountKey != "" && !accountKeyRe.MatchString(t.AccountKey) {
		errs = append(errs, fmt.Errorf("telegram account key must be 1 to %d letters, digits, dots, dashes or underscores", maxAccountKeyLen))
	}
	if t.StartTimeout <= 0 {
		errs = append(errs, errors.New("telegram start timeout must be positive"))
	}
	if t.LoginCodeExpiry <= 0 {
		errs = append(errs, errors.New("telegram login code expiry must be positive"))
	}
	if t.LoginCodeInterval <= 0 {
		errs = append(errs, errors.New("telegram login code interval must be positive"))
	}
	if t.LoginMaxAttempts < 1 {
		errs = append(errs, errors.New("telegram login max attempts must be at least 1"))
	}
	if t.LoginCodeRequestsPerHour < 1 {
		errs = append(errs, errors.New("telegram login code requests per hour must be at least 1"))
	}
	if t.LoginCodeRequestsPerDay < t.LoginCodeRequestsPerHour {
		errs = append(errs, errors.New("telegram login code requests per day must be at least the hourly cap"))
	}
	if t.LoginWrongGuessesPerDay < 1 {
		errs = append(errs, errors.New("telegram login wrong guesses per day must be at least 1"))
	}
	if t.AuthCheckInterval <= 0 {
		errs = append(errs, errors.New("telegram auth check interval must be positive"))
	}

	if len(errs) > 0 {
		return warnings, errors.Join(errs...)
	}
	if t.AccountKey == "" {
		t.AccountKey = deriveAccountKey(t.Phone.Reveal())
	}
	return warnings, nil
}

// secretValue returns the secret given as a value or read from a file, at
// most one of them. what names the file in errors and warnings.
func secretValue(value Secret, file, flagName, what string) (v, warning string, err error) {
	switch {
	case value.IsSet() && file != "":
		return "", "", fmt.Errorf("set only one of %s and %s-file", flagName, flagName)
	case file != "":
		return readSecretFile(file, what)
	default:
		return strings.TrimSpace(value.Reveal()), "", nil
	}
}

// deriveAccountKey names the account from its normalized phone number only,
// so a different account never reuses another's session row or lock, while
// rotating the api_hash or changing the api_id keeps them. The key does not
// show the number, but a phone number has little entropy and can be
// recovered from it by brute force: treat the key as personal data, and
// never log it whole.
func deriveAccountKey(phone string) string {
	sum := sha256.Sum256([]byte(accountKeyLabel + phone))
	return "acct-" + hex.EncodeToString(sum[:])[:32]
}

// normalizePhone strips spaces, dashes and parentheses and checks for a
// leading + followed by 7 to 15 digits (E.164).
func normalizePhone(s string) (string, bool) {
	var b strings.Builder
	for i, r := range strings.TrimSpace(s) {
		switch {
		case r == '+' && i == 0:
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '(' || r == ')':
		default:
			return "", false
		}
	}
	p := b.String()
	if !strings.HasPrefix(p, "+") {
		return "", false
	}
	if n := len(p) - 1; n < 7 || n > 15 {
		return "", false
	}
	return p, true
}
