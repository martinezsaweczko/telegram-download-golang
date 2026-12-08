package config

import (
	"errors"
	"fmt"
	"time"
)

// Backfill defaults and bounds.
const (
	// DefaultBackfillPageSize is the history page size, Telegram's maximum.
	DefaultBackfillPageSize = 100
	// MaxBackfillPageSize caps it.
	MaxBackfillPageSize = 100
	// DefaultBackfillPageDelay is the pause between two history pages.
	DefaultBackfillPageDelay = time.Second
	// minBackfillPageDelay keeps the walk slow and passive.
	minBackfillPageDelay = 100 * time.Millisecond
	// maxBackfillPageDelay keeps a backfill finite.
	maxBackfillPageDelay = time.Hour
	// DefaultBackfillBreakerFailures is how many consecutive failures
	// pause the backfill runner.
	DefaultBackfillBreakerFailures = 5
	// maxBackfillBreakerFailures keeps the breaker meaningful.
	maxBackfillBreakerFailures = 1000
	// DefaultBackfillMaxJobFailures is how many consecutive failures of
	// one job end it failed.
	DefaultBackfillMaxJobFailures = 10
	maxBackfillMaxJobFailures     = 1000
	// DefaultBackfillCooldown is the minimum time between two backfills of
	// a channel.
	DefaultBackfillCooldown = time.Hour
	minBackfillCooldown     = time.Minute
	maxBackfillCooldown     = 7 * 24 * time.Hour

	// DefaultDialogsCacheTTL is how long a dialog listing is reused.
	DefaultDialogsCacheTTL = time.Minute
	minDialogsCacheTTL     = time.Second
	maxDialogsCacheTTL     = time.Hour
	// DefaultChannelResolvesPerHour caps channel lookups in any hour.
	DefaultChannelResolvesPerHour = 20
	maxChannelResolvesPerHour     = 200
	// DefaultMaxChannels caps the enabled channels.
	DefaultMaxChannels = 100
	maxMaxChannels     = 10000
)

// BackfillConfig configures the backfill runner.
type BackfillConfig struct {
	// PageSize is the number of messages per history request.
	PageSize int
	// PageDelay is the pause between two history requests.
	PageDelay time.Duration
	// BreakerFailures is how many consecutive failures pause the runner.
	BreakerFailures int
	// MaxJobFailures is how many consecutive failures of one job end it
	// failed.
	MaxJobFailures int
	// Cooldown is the minimum time between two backfills of a channel.
	Cooldown time.Duration
}

// ChannelsConfig caps the Telegram traffic of the channel endpoints.
type ChannelsConfig struct {
	// DialogsCacheTTL is how long a dialog listing is reused.
	DialogsCacheTTL time.Duration
	// ResolvesPerHour caps channel lookups in any rolling hour.
	ResolvesPerHour int
	// MaxChannels caps the enabled channels.
	MaxChannels int
}

func (c *ChannelsConfig) validate() error {
	var errs []error
	if c.DialogsCacheTTL < minDialogsCacheTTL || c.DialogsCacheTTL > maxDialogsCacheTTL {
		errs = append(errs, fmt.Errorf("dialogs cache TTL must be between %s and %s", minDialogsCacheTTL, maxDialogsCacheTTL))
	}
	if c.ResolvesPerHour < 1 || c.ResolvesPerHour > maxChannelResolvesPerHour {
		errs = append(errs, fmt.Errorf("channel resolves per hour must be between 1 and %d", maxChannelResolvesPerHour))
	}
	if c.MaxChannels < 1 || c.MaxChannels > maxMaxChannels {
		errs = append(errs, fmt.Errorf("max channels must be between 1 and %d", maxMaxChannels))
	}
	return errors.Join(errs...)
}

func (b *BackfillConfig) validate() error {
	var errs []error
	if b.PageSize < 1 || b.PageSize > MaxBackfillPageSize {
		errs = append(errs, fmt.Errorf("backfill page size must be between 1 and %d", MaxBackfillPageSize))
	}
	if b.PageDelay < minBackfillPageDelay || b.PageDelay > maxBackfillPageDelay {
		errs = append(errs, fmt.Errorf("backfill page delay must be between %s and %s", minBackfillPageDelay, maxBackfillPageDelay))
	}
	if b.BreakerFailures < 1 || b.BreakerFailures > maxBackfillBreakerFailures {
		errs = append(errs, fmt.Errorf("backfill breaker failures must be between 1 and %d", maxBackfillBreakerFailures))
	}
	if b.MaxJobFailures < 1 || b.MaxJobFailures > maxBackfillMaxJobFailures {
		errs = append(errs, fmt.Errorf("backfill max job failures must be between 1 and %d", maxBackfillMaxJobFailures))
	}
	if b.Cooldown < minBackfillCooldown || b.Cooldown > maxBackfillCooldown {
		errs = append(errs, fmt.Errorf("backfill cooldown must be between %s and %s", minBackfillCooldown, maxBackfillCooldown))
	}
	return errors.Join(errs...)
}
