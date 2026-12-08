package model

import "time"

// WatchStatus is the live watch's state. The counters start at zero when
// the process starts.
type WatchStatus struct {
	// Enabled is false when the service runs without updates
	// (-watch-enabled=false).
	Enabled bool `json:"enabled"`
	// Running is true while the update stream is processed: the account is
	// authorized and the update manager runs.
	Running bool `json:"running"`
	// LastUpdateAt is when the latest channel message or gap arrived.
	LastUpdateAt *time.Time `json:"last_update_at,omitempty"`
	// Recorded counts documents queued for download.
	Recorded int64 `json:"recorded"`
	// Skipped counts documents recorded as skipped (protected content).
	Skipped int64 `json:"skipped"`
	// Ignored counts messages that recorded nothing: channels not
	// registered or disabled, no document, or another MIME type.
	Ignored int64 `json:"ignored"`
	// Duplicates counts documents already known (redeliveries, edits, or
	// found by a backfill first).
	Duplicates int64 `json:"duplicates"`
	// OverCap counts documents not queued because their channel reached
	// -watch-channel-docs-per-hour.
	OverCap int64 `json:"over_cap"`
	// GapsReported counts missed ranges Telegram reported, stored as the
	// channel's pending range until gap jobs cover it.
	GapsReported int64 `json:"gaps_reported"`
	// GapJobs counts backfill jobs queued to recover missed messages.
	GapJobs int64 `json:"gap_jobs"`
	// GapsDropped counts gaps of unknown extent, never backfilled: no
	// message of the channel known yet, or its newest message unknown.
	GapsDropped int64 `json:"gaps_dropped"`
	// GapsTruncated counts gap jobs that left the older part of their
	// range pending, because it was larger than -watch-gap-max-messages.
	GapsTruncated int64 `json:"gaps_truncated"`
}
