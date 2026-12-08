package config

import (
	"errors"
	"fmt"
	"time"
)

// Live watch defaults and bounds.
const (
	// DefaultWatchGapCooldown is the minimum time between two gap jobs of
	// a channel.
	DefaultWatchGapCooldown = 10 * time.Minute
	minWatchGapCooldown     = time.Minute
	maxWatchGapCooldown     = 24 * time.Hour
	// DefaultWatchGapGlobalInterval is the minimum time between two gap
	// jobs of any channels.
	DefaultWatchGapGlobalInterval = time.Minute
	minWatchGapGlobalInterval     = 10 * time.Second
	maxWatchGapGlobalInterval     = 24 * time.Hour
	// DefaultWatchChannelDocsPerHour caps the live documents queued per
	// channel and hour.
	DefaultWatchChannelDocsPerHour = 200
	maxWatchChannelDocsPerHour     = 10000
	// DefaultWatchGapMaxMessages caps the messages one gap job covers.
	DefaultWatchGapMaxMessages = 5000
	maxWatchGapMaxMessages     = 100000
	// DefaultWatchChannelCacheTTL is how long the registered channels are
	// reused by the watch.
	DefaultWatchChannelCacheTTL = 30 * time.Second
	minWatchChannelCacheTTL     = time.Second
	maxWatchChannelCacheTTL     = 10 * time.Minute
)

// WatchConfig configures the live watch.
type WatchConfig struct {
	// Enabled subscribes to Telegram updates and records new posts.
	Enabled bool
	// GapCooldown is the minimum time between two gap jobs of a channel.
	GapCooldown time.Duration
	// GapGlobalInterval is the minimum time between two gap jobs of any
	// channels.
	GapGlobalInterval time.Duration
	// GapMaxMessages caps one gap job; the older rest of a larger gap
	// stays pending for later jobs.
	GapMaxMessages int
	// ChannelCacheTTL is how long the registered channels are reused.
	ChannelCacheTTL time.Duration
	// ChannelDocsPerHour caps the live documents queued per channel and
	// hour; more are ignored.
	ChannelDocsPerHour int
}

func (w *WatchConfig) validate() error {
	var errs []error
	if w.GapCooldown < minWatchGapCooldown || w.GapCooldown > maxWatchGapCooldown {
		errs = append(errs, fmt.Errorf("watch gap cooldown must be between %s and %s", minWatchGapCooldown, maxWatchGapCooldown))
	}
	if w.GapMaxMessages < 1 || w.GapMaxMessages > maxWatchGapMaxMessages {
		errs = append(errs, fmt.Errorf("watch gap max messages must be between 1 and %d", maxWatchGapMaxMessages))
	}
	if w.ChannelCacheTTL < minWatchChannelCacheTTL || w.ChannelCacheTTL > maxWatchChannelCacheTTL {
		errs = append(errs, fmt.Errorf("watch channel cache TTL must be between %s and %s", minWatchChannelCacheTTL, maxWatchChannelCacheTTL))
	}
	if w.GapGlobalInterval < minWatchGapGlobalInterval || w.GapGlobalInterval > maxWatchGapGlobalInterval {
		errs = append(errs, fmt.Errorf("watch gap global interval must be between %s and %s", minWatchGapGlobalInterval, maxWatchGapGlobalInterval))
	}
	if w.ChannelDocsPerHour < 1 || w.ChannelDocsPerHour > maxWatchChannelDocsPerHour {
		errs = append(errs, fmt.Errorf("watch channel docs per hour must be between 1 and %d", maxWatchChannelDocsPerHour))
	}
	return errors.Join(errs...)
}
