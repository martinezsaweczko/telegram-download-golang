package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"
	"unicode/utf8"
)

// LoginState is a state of the Telegram login state machine.
type LoginState string

// Login states. See LoginService for the transitions.
const (
	// StateUnauthorized: no authorized session and no login in progress.
	StateUnauthorized LoginState = "unauthorized"
	// StateCodeRequested: a code request is being sent to Telegram.
	StateCodeRequested LoginState = "code_requested"
	// StateCodeSent: Telegram sent a code; submit it.
	StateCodeSent LoginState = "code_sent"
	// StateSigningIn: a submitted code is being checked.
	StateSigningIn LoginState = "signing_in"
	// StatePasswordRequired: the code was accepted; submit the 2FA password.
	StatePasswordRequired LoginState = "password_required"
	// StateCheckingPassword: a submitted password is being checked.
	StateCheckingPassword LoginState = "checking_password"
	// StateAuthorized: the session is authorized.
	StateAuthorized LoginState = "authorized"
	// StateFailed: the login attempt ended; see FailureReason. Request a
	// new code to start again.
	StateFailed LoginState = "failed"
)

// FailureReason says why a login attempt ended in StateFailed.
type FailureReason string

// Failure reasons.
const (
	ReasonInvalidPhone    FailureReason = "invalid_phone"
	ReasonPhoneBanned     FailureReason = "phone_banned"
	ReasonSignUpRequired  FailureReason = "sign_up_required"
	ReasonCodeExpired     FailureReason = "code_expired"
	ReasonTooManyAttempts FailureReason = "too_many_attempts"
	ReasonFloodWait       FailureReason = "flood_wait"
	ReasonAuthLost        FailureReason = "auth_lost"
	ReasonTimeout         FailureReason = "timeout"
	ReasonTelegramError   FailureReason = "telegram_error"
	// ReasonInternalError: the step failed inside this service (a bug).
	ReasonInternalError FailureReason = "internal_error"
)

// AttemptError describes the last wrong code or password, which did not end
// the attempt.
type AttemptError string

// Attempt errors.
const (
	AttemptInvalidCode     AttemptError = "invalid_code"
	AttemptInvalidPassword AttemptError = "invalid_password"
)

// Login service defaults.
const (
	// DefaultLoginStepTimeout bounds one background step. Flood waits of
	// up to a minute are waited out by the client, up to five times.
	DefaultLoginStepTimeout = 5 * time.Minute
	// unknownFloodWait is assumed when Telegram reports too many attempts
	// without a duration (PHONE_NUMBER_FLOOD): long, so no flood limit is
	// ever shortened.
	unknownFloodWait = time.Hour

	// DefaultCodeRequestsPerHour, DefaultCodeRequestsPerDay and
	// DefaultWrongGuessesPerDay are the rolling caps. They survive new code
	// requests, unlike the per-code attempt limit.
	DefaultCodeRequestsPerHour = 5
	DefaultCodeRequestsPerDay  = 10
	DefaultWrongGuessesPerDay  = 15
	// DefaultAuthCheckInterval is how often an authorized session is
	// checked with Telegram.
	DefaultAuthCheckInterval = 15 * time.Minute

	// Retry delays of the startup authorization check after a transient
	// failure.
	authRetryInitial = 5 * time.Second
	authRetryMax     = 5 * time.Minute

	hourWindow = time.Hour
	dayWindow  = 24 * time.Hour

	minCodeLength     = 4
	maxCodeLength     = 8
	maxPasswordLength = 256
)

var (
	// ErrInvalidTransition matches every *TransitionError.
	ErrInvalidTransition = errors.New("login step not allowed in the current state")
	// ErrInvalidInput reports a malformed code or password. It does not
	// count as an attempt.
	ErrInvalidInput = errors.New("invalid login input")
	// ErrLoginNotStarted is returned before Start or after Shutdown.
	ErrLoginNotStarted = errors.New("login service is not running")
	// ErrLoginAlreadyStarted is returned by a second Start.
	ErrLoginAlreadyStarted = errors.New("login service already started")
)

// TransitionError reports a login step that the current state does not
// allow, such as submitting a code before one was sent.
type TransitionError struct {
	Action string
	State  LoginState
}

func (e *TransitionError) Error() string {
	return fmt.Sprintf("cannot %s while the login state is %s", e.Action, e.State)
}

// Is makes errors.Is(err, ErrInvalidTransition) match.
func (e *TransitionError) Is(target error) bool { return target == ErrInvalidTransition }

// RateLimitError reports that a login step is not allowed yet: the code
// interval, an hourly or daily cap, or a Telegram flood wait.
type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("too many login attempts: retry in %s", e.RetryAfter.Round(time.Second))
}

// LoginStatus is a snapshot of the login state. It never contains the code
// hash, a code, a password or the phone number.
type LoginStatus struct {
	State LoginState
	// FailureReason is set in StateFailed.
	FailureReason FailureReason
	// LastError is the last wrong code or password of this attempt.
	LastError AttemptError
	// AttemptsLeft is the number of wrong codes or passwords still accepted
	// for the current code; zero when no code is pending.
	AttemptsLeft int
	// CodeDelivery is where the pending code was sent.
	CodeDelivery CodeDelivery
	// ExpiresAt is when the pending code (or 2FA step) expires; zero when
	// none is pending.
	ExpiresAt time.Time
	// RetryAfter is how long until a new code may be requested; zero when
	// one may be requested now (or the state does not allow it at all).
	RetryAfter time.Duration
	// FloodWait is how long the client still honours a Telegram flood wait.
	FloodWait time.Duration
	// Connection is the client's connection status.
	Connection ConnectionStatus
	// User is the authorized account, in StateAuthorized.
	User *TelegramUser
}

// LoginServiceConfig configures NewLoginService.
type LoginServiceConfig struct {
	Telegram TelegramAuth
	// Connection reports the client's status; nil reports it as unknown.
	Connection TelegramConnection
	// CodeExpiry is how long a code, and the 2FA step after it, is usable.
	CodeExpiry time.Duration
	// CodeInterval is the minimum time between code requests.
	CodeInterval time.Duration
	// MaxAttempts is the number of wrong codes per requested code, and
	// separately of wrong passwords per 2FA step.
	MaxAttempts int
	// CodeRequestsPerHour and CodeRequestsPerDay cap code requests over
	// rolling windows; zero means the default.
	CodeRequestsPerHour int
	CodeRequestsPerDay  int
	// WrongGuessesPerDay caps wrong codes and passwords together over a
	// rolling day; zero means the default.
	WrongGuessesPerDay int
	// AuthCheckInterval is how often an authorized session is checked with
	// Telegram; zero means the default.
	AuthCheckInterval time.Duration
	// After waits on the clock, like time.After; nil means time.After.
	After func(time.Duration) <-chan time.Time
	// StepTimeout bounds one background step; zero means
	// DefaultLoginStepTimeout.
	StepTimeout time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Log receives state transitions; nil discards them. Records never
	// contain secrets.
	Log *slog.Logger
	// Metrics counts lost authorizations; nil records nothing.
	Metrics LoginMetrics
}

// LoginService runs the Telegram login as an explicit state machine:
//
//	unauthorized|code_sent|password_required|failed --RequestCode--> code_requested
//	code_requested --code sent--> code_sent
//	code_requested --error--> failed
//	code_sent --SubmitCode--> signing_in
//	signing_in --ok--> authorized
//	signing_in --2FA needed--> password_required
//	signing_in --wrong code--> code_sent, or failed(too_many_attempts)
//	signing_in --error--> failed
//	password_required --SubmitPassword--> checking_password
//	checking_password --ok--> authorized
//	checking_password --wrong password--> password_required, or failed(too_many_attempts)
//	checking_password --error--> failed
//	code_sent|password_required --expiry--> failed(code_expired)
//	authorized --authorization lost--> failed(auth_lost)
//	any step --panic--> failed(internal_error)
//
// The code step and the 2FA step each allow MaxAttempts wrong guesses.
// Rolling caps bound the totals whatever the number of codes: code
// requests per hour and per day, and wrong guesses per day. Past a cap the
// step returns a *RateLimitError until the window frees.
//
// While authorized, the session is checked with Telegram every
// AuthCheckInterval; a definite "not authorized" moves to
// failed(auth_lost).
//
// Every other step is rejected with a *TransitionError. The steps that call
// Telegram return at once and run in the background under the context given
// to Start, so a flood wait never holds an HTTP request open; poll Status.
//
// The code hash lives only in memory and is cleared whenever the attempt
// leaves the code step. Codes and passwords are never stored: they are
// passed to the background step and dropped. Neither appears in logs,
// errors or LoginStatus.
type LoginService struct {
	tg                TelegramAuth
	conn              TelegramConnection
	codeExpiry        time.Duration
	codeInterval      time.Duration
	maxAttempts       int
	codesPerHour      int
	codesPerDay       int
	guessesPerDay     int
	authCheckInterval time.Duration
	stepTimeout       time.Duration
	now               func() time.Time
	after             func(time.Duration) <-chan time.Time
	log               *slog.Logger
	metrics           LoginMetrics

	mu      sync.Mutex
	started bool
	base    context.Context
	cancel  context.CancelFunc
	// steps tracks login steps; monitorWG the authorization monitor.
	steps     sync.WaitGroup
	monitorWG sync.WaitGroup
	state     LoginState
	reason    FailureReason
	lastError AttemptError
	attempts  int
	handle    CodeHandle
	delivery  CodeDelivery
	expiresAt time.Time
	// nextCodeAt is the earliest time of the next code request: the code
	// interval or a flood wait, whichever ends later.
	nextCodeAt time.Time
	// codeRequests and wrongGuesses are the times within the last day,
	// oldest first, for the rolling caps.
	codeRequests []time.Time
	wrongGuesses []time.Time
	user         *TelegramUser
	// changed is closed and replaced at every state change.
	changed chan struct{}
	// gen identifies the current background step; a result from an older
	// step is ignored.
	gen uint64
}

// NewLoginService validates cfg and returns a service in StateUnauthorized.
// Call Start before using it.
func NewLoginService(cfg LoginServiceConfig) (*LoginService, error) {
	switch {
	case cfg.Telegram == nil:
		return nil, errors.New("login service: Telegram is required")
	case cfg.CodeExpiry <= 0 || cfg.CodeInterval <= 0:
		return nil, errors.New("login service: code expiry and interval must be positive")
	case cfg.MaxAttempts < 1:
		return nil, errors.New("login service: max attempts must be at least 1")
	case cfg.StepTimeout < 0 || cfg.AuthCheckInterval < 0:
		return nil, errors.New("login service: step timeout and auth check interval cannot be negative")
	case cfg.CodeRequestsPerHour < 0 || cfg.CodeRequestsPerDay < 0 || cfg.WrongGuessesPerDay < 0:
		return nil, errors.New("login service: rate caps cannot be negative")
	}
	if cfg.StepTimeout == 0 {
		cfg.StepTimeout = DefaultLoginStepTimeout
	}
	cfg.CodeRequestsPerHour = orDefault(cfg.CodeRequestsPerHour, DefaultCodeRequestsPerHour)
	cfg.CodeRequestsPerDay = orDefault(cfg.CodeRequestsPerDay, DefaultCodeRequestsPerDay)
	cfg.WrongGuessesPerDay = orDefault(cfg.WrongGuessesPerDay, DefaultWrongGuessesPerDay)
	if cfg.AuthCheckInterval == 0 {
		cfg.AuthCheckInterval = DefaultAuthCheckInterval
	}
	if cfg.After == nil {
		cfg.After = time.After
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Metrics == nil {
		cfg.Metrics = NopMetrics{}
	}
	return &LoginService{
		tg:                cfg.Telegram,
		conn:              cfg.Connection,
		codeExpiry:        cfg.CodeExpiry,
		codeInterval:      cfg.CodeInterval,
		maxAttempts:       cfg.MaxAttempts,
		codesPerHour:      cfg.CodeRequestsPerHour,
		codesPerDay:       cfg.CodeRequestsPerDay,
		guessesPerDay:     cfg.WrongGuessesPerDay,
		authCheckInterval: cfg.AuthCheckInterval,
		stepTimeout:       cfg.StepTimeout,
		now:               cfg.Now,
		after:             cfg.After,
		log:               cfg.Log,
		metrics:           cfg.Metrics,
		state:             StateUnauthorized,
		changed:           make(chan struct{}),
	}, nil
}

func orDefault(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// Start checks whether the stored session is already authorized, which
// makes the state StateAuthorized without any login, and starts the
// background authorization checks. A failed check (network, timeout,
// flood wait) is not fatal: the state stays unauthorized, so a login is
// still accepted, and the check is retried with backoff.
//
// ctx is the application's lifecycle context: background steps run under
// it, so they outlive the HTTP requests that start them. Start may be
// called once.
func (s *LoginService) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return ErrLoginAlreadyStarted
	}
	s.started = true
	s.mu.Unlock()

	checkCtx, cancel := context.WithTimeout(ctx, s.stepTimeout)
	st, err := s.tg.AuthStatus(checkCtx)
	cancel()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.base, s.cancel = context.WithCancel(ctx)
	checked := err == nil
	if err != nil {
		s.log.WarnContext(ctx, "Could not check the Telegram authorization at startup; retrying in the background", LogError(err))
	} else if st.Authorized {
		user := st.User
		s.user = &user
		s.setStateLocked(ctx, StateAuthorized)
	}
	s.log.InfoContext(ctx, "Telegram login state at startup", "state", s.state, "checked", checked)
	base := s.base
	s.monitorWG.Go(func() { s.monitor(base, checked) })
	return nil
}

// monitor checks the authorization in the background. Until a first check
// succeeds it retries with backoff; afterwards, while authorized, it checks
// every authCheckInterval and records a definite loss. Transient errors
// are only logged.
func (s *LoginService) monitor(ctx context.Context, checked bool) {
	backoff := authRetryInitial
	for {
		delay := s.authCheckInterval
		if !checked {
			delay = backoff
		}
		select {
		case <-ctx.Done():
			return
		case <-s.after(delay):
		}

		s.mu.Lock()
		state, gen := s.state, s.gen
		s.mu.Unlock()
		if checked && state != StateAuthorized {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, s.stepTimeout)
		st, err := s.tg.AuthStatus(cctx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.log.WarnContext(ctx, "Telegram authorization check failed; will retry", LogError(err), "checked_before", checked)
			if !checked {
				backoff = min(2*backoff, authRetryMax)
			}
			continue
		}
		s.applyAuthCheck(ctx, gen, st, checked)
		checked = true
	}
}

// applyAuthCheck applies a check result, unless a login step ran since the
// check started.
func (s *LoginService) applyAuthCheck(ctx context.Context, gen uint64, st AuthStatus, checkedBefore bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen != s.gen || s.base == nil || s.base.Err() != nil {
		return
	}
	switch {
	case st.Authorized && !checkedBefore && s.state == StateUnauthorized:
		user := st.User
		s.user = &user
		s.setStateLocked(ctx, StateAuthorized)
	case !st.Authorized && s.state == StateAuthorized:
		s.log.WarnContext(ctx, "Telegram reports the session as no longer authorized")
		s.endLocked(ctx, ReasonAuthLost)
	}
}

// Shutdown cancels background steps and waits for them until ctx ends.
func (s *LoginService) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
	}
	s.base = nil
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		s.steps.Wait()
		s.monitorWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for login steps: %w", ctx.Err())
	}
}

// Status returns the current state.
func (s *LoginService) Status(ctx context.Context) LoginStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.refreshLocked(ctx, now)
	return s.statusLocked(now)
}

// RequestCode asks Telegram for a login code in the background. It returns
// a *RateLimitError when the previous request was too recent or a flood
// wait is pending, and a *TransitionError while a step is in progress or
// when already authorized.
func (s *LoginService) RequestCode(ctx context.Context) (LoginStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.base == nil {
		return s.statusLocked(now), ErrLoginNotStarted
	}
	s.refreshLocked(ctx, now)
	switch s.state {
	case StateUnauthorized, StateCodeSent, StatePasswordRequired, StateFailed:
	default:
		return s.statusLocked(now), &TransitionError{Action: "request a login code", State: s.state}
	}
	if s.conn != nil && s.conn.ConnectionStatus().Frozen {
		return s.statusLocked(now), ErrAccountFrozen
	}
	if wait := s.codeWaitLocked(now); wait > 0 {
		return s.statusLocked(now), &RateLimitError{RetryAfter: wait}
	}

	s.clearAttemptLocked()
	s.nextCodeAt = now.Add(s.codeInterval)
	s.codeRequests = append(s.codeRequests, now)
	s.setStateLocked(ctx, StateCodeRequested)
	s.goStepLocked(func(ctx context.Context, gen uint64) {
		sent, err := s.tg.SendCode(ctx)
		s.finishSendCode(ctx, gen, sent, err)
	})
	return s.statusLocked(now), nil
}

// SubmitCode checks a login code in the background. The code must be 4 to
// 8 digits; anything else returns ErrInvalidInput without counting as an
// attempt.
func (s *LoginService) SubmitCode(ctx context.Context, code string) (LoginStatus, error) {
	if !validCode(code) {
		return s.Status(ctx), fmt.Errorf("%w: the code must be %d to %d digits", ErrInvalidInput, minCodeLength, maxCodeLength)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.base == nil {
		return s.statusLocked(now), ErrLoginNotStarted
	}
	s.refreshLocked(ctx, now)
	if s.state != StateCodeSent {
		return s.statusLocked(now), &TransitionError{Action: "submit a login code", State: s.state}
	}
	if wait := s.guessWaitLocked(now); wait > 0 {
		return s.statusLocked(now), &RateLimitError{RetryAfter: wait}
	}

	handle := s.handle
	s.setStateLocked(ctx, StateSigningIn)
	s.goStepLocked(func(ctx context.Context, gen uint64) {
		user, err := s.tg.SignIn(ctx, handle, code)
		s.finishSignIn(ctx, gen, user, err)
	})
	return s.statusLocked(now), nil
}

// SubmitPassword checks the 2FA password in the background. The password
// must be 1 to 256 characters of valid UTF-8; it is not trimmed.
func (s *LoginService) SubmitPassword(ctx context.Context, password string) (LoginStatus, error) {
	if password == "" || !utf8.ValidString(password) || utf8.RuneCountInString(password) > maxPasswordLength {
		return s.Status(ctx), fmt.Errorf("%w: the password must be 1 to %d characters", ErrInvalidInput, maxPasswordLength)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.base == nil {
		return s.statusLocked(now), ErrLoginNotStarted
	}
	s.refreshLocked(ctx, now)
	if s.state != StatePasswordRequired {
		return s.statusLocked(now), &TransitionError{Action: "submit the 2FA password", State: s.state}
	}
	if wait := s.guessWaitLocked(now); wait > 0 {
		return s.statusLocked(now), &RateLimitError{RetryAfter: wait}
	}

	s.setStateLocked(ctx, StateCheckingPassword)
	s.goStepLocked(func(ctx context.Context, gen uint64) {
		user, err := s.tg.CheckPassword(ctx, password)
		s.finishPassword(ctx, gen, user, err)
	})
	return s.statusLocked(now), nil
}

// goStepLocked runs step in the background under the lifecycle context,
// bounded by the step timeout. A panic in the step ends the attempt.
func (s *LoginService) goStepLocked(step func(ctx context.Context, gen uint64)) {
	s.gen++
	gen := s.gen
	base := s.base
	s.steps.Go(func() {
		ctx, cancel := context.WithTimeout(base, s.stepTimeout)
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				s.recoverStep(ctx, gen, r)
			}
		}()
		step(ctx, gen)
	})
}

// recoverStep logs a panic of a step and ends the attempt. Only the
// panic's Go type and the stack are logged: the value could hold a code or
// a password. The step's own deferred unlocks have run by now.
func (s *LoginService) recoverStep(ctx context.Context, gen uint64, r any) {
	s.log.ErrorContext(ctx, "Telegram login step panicked", "panic_type", fmt.Sprintf("%T", r), "stack", string(debug.Stack()))
	if !s.begin(ctx, gen) {
		return
	}
	defer s.mu.Unlock()
	s.endLocked(ctx, ReasonInternalError)
}

// begin locks the service for a step result. It returns false, unlocked,
// when the result is stale: the service shut down or moved on.
func (s *LoginService) begin(ctx context.Context, gen uint64) bool {
	s.mu.Lock()
	if gen != s.gen || s.base == nil || s.base.Err() != nil {
		s.mu.Unlock()
		s.log.DebugContext(ctx, "Ignoring a stale login step result")
		return false
	}
	return true
}

func (s *LoginService) finishSendCode(ctx context.Context, gen uint64, sent SentCode, err error) {
	if !s.begin(ctx, gen) {
		return
	}
	defer s.mu.Unlock()
	now := s.now()
	if err != nil {
		s.failLocked(ctx, now, "request a login code", err)
		return
	}
	s.handle = sent.Handle
	s.delivery = sent.Delivery
	s.expiresAt = now.Add(s.codeExpiry)
	s.setStateLocked(ctx, StateCodeSent)
}

func (s *LoginService) finishSignIn(ctx context.Context, gen uint64, user TelegramUser, err error) {
	if !s.begin(ctx, gen) {
		return
	}
	defer s.mu.Unlock()
	now := s.now()
	switch {
	case err == nil:
		s.authorizeLocked(ctx, user)
	case errors.Is(err, ErrPasswordNeeded):
		// The code hash is spent; the 2FA step gets a fresh expiry and its
		// own attempt budget. The daily cap still bounds the total.
		s.handle = CodeHandle{}
		s.lastError = ""
		s.attempts = 0
		s.expiresAt = now.Add(s.codeExpiry)
		s.setStateLocked(ctx, StatePasswordRequired)
	case errors.Is(err, ErrInvalidCode):
		s.wrongAttemptLocked(ctx, AttemptInvalidCode, StateCodeSent)
	default:
		s.failLocked(ctx, now, "sign in", err)
	}
}

func (s *LoginService) finishPassword(ctx context.Context, gen uint64, user TelegramUser, err error) {
	if !s.begin(ctx, gen) {
		return
	}
	defer s.mu.Unlock()
	now := s.now()
	switch {
	case err == nil:
		s.authorizeLocked(ctx, user)
	case errors.Is(err, ErrInvalidPassword):
		s.wrongAttemptLocked(ctx, AttemptInvalidPassword, StatePasswordRequired)
	default:
		s.failLocked(ctx, now, "check the 2FA password", err)
	}
}

// wrongAttemptLocked counts a wrong code or password. Reaching the step's
// limit or the daily cap ends the attempt, which forces a new code request.
func (s *LoginService) wrongAttemptLocked(ctx context.Context, what AttemptError, back LoginState) {
	now := s.now()
	s.attempts++
	s.wrongGuesses = append(pruneWindow(s.wrongGuesses, now, dayWindow), now)
	if s.attempts >= s.maxAttempts || s.guessWaitLocked(now) > 0 {
		s.endLocked(ctx, ReasonTooManyAttempts)
		return
	}
	s.lastError = what
	s.setStateLocked(ctx, back)
}

func (s *LoginService) authorizeLocked(ctx context.Context, user TelegramUser) {
	s.clearAttemptLocked()
	s.user = &user
	s.setStateLocked(ctx, StateAuthorized)
}

// failLocked ends the attempt with the reason matching err.
func (s *LoginService) failLocked(ctx context.Context, now time.Time, action string, err error) {
	var flood *FloodWaitError
	reason := ReasonTelegramError
	switch {
	case errors.As(err, &flood):
		reason = ReasonFloodWait
		wait := flood.Wait
		if wait <= 0 {
			wait = unknownFloodWait
		}
		if until := now.Add(wait); until.After(s.nextCodeAt) {
			s.nextCodeAt = until
		}
	case errors.Is(err, ErrCodeExpired):
		reason = ReasonCodeExpired
	case errors.Is(err, ErrSignUpRequired):
		reason = ReasonSignUpRequired
	case errors.Is(err, ErrInvalidPhone):
		reason = ReasonInvalidPhone
	case errors.Is(err, ErrPhoneBanned):
		reason = ReasonPhoneBanned
	case errors.Is(err, context.DeadlineExceeded):
		reason = ReasonTimeout
	}
	s.log.WarnContext(ctx, "Telegram login step failed", "action", action, "reason", reason, LogError(err))
	s.endLocked(ctx, reason)
}

// endLocked moves to StateFailed and forgets the attempt.
func (s *LoginService) endLocked(ctx context.Context, reason FailureReason) {
	if reason == ReasonAuthLost {
		s.metrics.AuthLost(ctx)
	}
	s.clearAttemptLocked()
	s.reason = reason
	s.setStateLocked(ctx, StateFailed)
}

// clearAttemptLocked forgets everything about the current attempt,
// including the code hash.
func (s *LoginService) clearAttemptLocked() {
	s.handle = CodeHandle{}
	s.delivery = ""
	s.expiresAt = time.Time{}
	s.attempts = 0
	s.lastError = ""
	s.reason = ""
	s.user = nil
}

// refreshLocked applies the transitions driven by time and by the client:
// expiry of the pending code and loss of the authorization.
func (s *LoginService) refreshLocked(ctx context.Context, now time.Time) {
	switch s.state {
	case StateCodeSent, StatePasswordRequired:
		if !now.Before(s.expiresAt) {
			s.endLocked(ctx, ReasonCodeExpired)
		}
	case StateAuthorized:
		if s.conn != nil && s.conn.ConnectionStatus().AuthLost {
			s.endLocked(ctx, ReasonAuthLost)
		}
	}
}

func (s *LoginService) setStateLocked(ctx context.Context, next LoginState) {
	if next == s.state {
		return
	}
	s.log.InfoContext(ctx, "Telegram login state changed", "from", s.state, "to", next, "reason", s.reason)
	s.state = next
	close(s.changed)
	s.changed = make(chan struct{})
}

// Changed returns a channel closed at the next state change. Take it
// before reading Status, so no change between the two is missed.
func (s *LoginService) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

func (s *LoginService) statusLocked(now time.Time) LoginStatus {
	st := LoginStatus{
		State:         s.state,
		FailureReason: s.reason,
		LastError:     s.lastError,
		CodeDelivery:  s.delivery,
		ExpiresAt:     s.expiresAt,
		Connection:    ConnectionStatus{State: ConnectionUnknown},
	}
	switch s.state {
	case StateCodeSent, StateSigningIn, StatePasswordRequired, StateCheckingPassword:
		st.AttemptsLeft = min(s.maxAttempts-s.attempts, s.guessesPerDay-countSince(s.wrongGuesses, now.Add(-dayWindow)))
	}
	if s.conn != nil {
		st.Connection = s.conn.ConnectionStatus()
		if wait := st.Connection.FloodWaitUntil.Sub(now); wait > 0 {
			st.FloodWait = wait
		}
	}
	switch s.state {
	case StateUnauthorized, StateCodeSent, StatePasswordRequired, StateFailed:
		if wait := s.codeWaitLocked(now); wait > 0 {
			st.RetryAfter = wait
		}
	}
	if s.user != nil {
		user := *s.user
		st.User = &user
	}
	return st
}

// codeWaitLocked returns how long until a new code may be requested: the
// code interval or a flood wait, the hourly and daily code caps, and the
// daily wrong-guess cap (a code that cannot be checked is not sent).
func (s *LoginService) codeWaitLocked(now time.Time) time.Duration {
	s.codeRequests = pruneWindow(s.codeRequests, now, dayWindow)
	return max(
		s.nextCodeAt.Sub(now),
		windowWait(s.codeRequests, s.codesPerHour, hourWindow, now),
		windowWait(s.codeRequests, s.codesPerDay, dayWindow, now),
		s.guessWaitLocked(now),
		0,
	)
}

// guessWaitLocked returns how long until another wrong guess is allowed
// under the daily cap.
func (s *LoginService) guessWaitLocked(now time.Time) time.Duration {
	s.wrongGuesses = pruneWindow(s.wrongGuesses, now, dayWindow)
	return windowWait(s.wrongGuesses, s.guessesPerDay, dayWindow, now)
}

// windowWait returns how long until fewer than n of times (oldest first)
// fall within the window ending at now.
func windowWait(times []time.Time, n int, window time.Duration, now time.Time) time.Duration {
	if countSince(times, now.Add(-window)) < n {
		return 0
	}
	return max(times[len(times)-n].Add(window).Sub(now), 0)
}

// countSince counts the times (oldest first) after since.
func countSince(times []time.Time, since time.Time) int {
	n := 0
	for i := len(times) - 1; i >= 0 && times[i].After(since); i-- {
		n++
	}
	return n
}

// pruneWindow drops the times (oldest first) older than the window.
func pruneWindow(times []time.Time, now time.Time, window time.Duration) []time.Time {
	since := now.Add(-window)
	i := 0
	for i < len(times) && !times[i].After(since) {
		i++
	}
	return times[i:]
}

// validCode reports whether code is minCodeLength to maxCodeLength ASCII
// digits.
func validCode(code string) bool {
	if len(code) < minCodeLength || len(code) > maxCodeLength {
		return false
	}
	for i := range len(code) {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}
