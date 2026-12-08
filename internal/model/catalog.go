package model

import "time"

// TelegramDialog is a channel the account can read, as Telegram reports
// it.
type TelegramDialog struct {
	ID       int64  `json:"id" example:"1234567890"`
	Title    string `json:"title" example:"Papers"`
	Username string `json:"username,omitempty" example:"papers"`
	// Kind is broadcast (a channel) or supergroup.
	Kind string `json:"kind" enums:"broadcast,supergroup" example:"broadcast"`
	// Protected is true when the channel forbids forwarding: its documents
	// are never downloaded.
	Protected bool `json:"protected"`
	// Left is true when the account is not a member.
	Left bool `json:"left"`
}

// TelegramDialogList lists the account's readable channels.
type TelegramDialogList struct {
	Channels []TelegramDialog `json:"channels"`
	// Truncated is true when the account has more dialogs than one listing
	// reads (1000).
	Truncated bool `json:"truncated"`
}

// RegisterChannelRequest registers a channel the account already reads.
type RegisterChannelRequest struct {
	// Channel is "@username" or the numeric channel ID.
	Channel string `json:"channel" example:"@papers"`
	// MimeTypes are the exact MIME types to download; empty means
	// application/pdf.
	MimeTypes []string `json:"mime_types,omitempty" example:"application/pdf"`
}

// UpdateChannelRequest changes a channel; absent fields stay as they are.
type UpdateChannelRequest struct {
	Enabled *bool `json:"enabled,omitempty"`
	// MimeTypes replaces the filter; an empty list restores
	// application/pdf.
	MimeTypes []string `json:"mime_types,omitempty"`
}

// Channel is a registered channel.
type Channel struct {
	ChannelID int64    `json:"channel_id" example:"1234567890"`
	Username  string   `json:"username,omitempty" example:"papers"`
	Title     string   `json:"title" example:"Papers"`
	MimeTypes []string `json:"mime_types" example:"application/pdf"`
	Enabled   bool     `json:"enabled"`
	// BackfillCursorMessageID is the oldest message a backfill reached.
	BackfillCursorMessageID *int64    `json:"backfill_cursor_message_id,omitempty"`
	CreatedAt               time.Time `json:"created_at"`
	UpdatedAt               time.Time `json:"updated_at"`
}

// ChannelRegistration is the result of registering a channel.
type ChannelRegistration struct {
	Channel Channel `json:"channel"`
	Kind    string  `json:"kind" enums:"broadcast,supergroup"`
	// Protected is true when the channel forbids forwarding: every
	// document found in it is recorded as skipped and never downloaded.
	Protected bool `json:"protected"`
	// Warning explains the consequence of Protected.
	Warning string `json:"warning,omitempty"`
}

// ChannelList lists the registered channels.
type ChannelList struct {
	Channels []Channel `json:"channels"`
}

// BackfillRequest bounds a backfill (inclusive); absent bounds mean the
// oldest and the newest message.
type BackfillRequest struct {
	FromMessageID *int64 `json:"from_message_id,omitempty" example:"1"`
	ToMessageID   *int64 `json:"to_message_id,omitempty" example:"5000"`
}

// Job is a backfill job.
type Job struct {
	ID   int64  `json:"id" example:"7"`
	Kind string `json:"kind" enums:"backfill"`
	// Origin is manual for a job created through the API, gap for one the
	// live watch created to recover missed messages.
	Origin    string `json:"origin" enums:"manual,gap"`
	ChannelID int64  `json:"channel_id" example:"1234567890"`
	Status    string `json:"status" enums:"queued,running,done,failed,cancelled"`
	// FromMessageID and ToMessageID are the bounds; absent for the oldest
	// and the newest message.
	FromMessageID *int64 `json:"from_message_id,omitempty"`
	ToMessageID   *int64 `json:"to_message_id,omitempty"`
	// CursorMessageID is the oldest message processed so far.
	CursorMessageID  *int64 `json:"cursor_message_id,omitempty"`
	MessagesScanned  int64  `json:"messages_scanned"`
	DocumentsQueued  int64  `json:"documents_queued"`
	DocumentsSkipped int64  `json:"documents_skipped"`
	// LastError is an error class such as channel_not_readable.
	LastError  string     `json:"last_error,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// JobList is a page of jobs, newest first.
type JobList struct {
	Jobs []Job `json:"jobs"`
	// NextCursor, when present, is the cursor of the next page.
	NextCursor int64 `json:"next_cursor,omitempty"`
}

// JobConflictError is returned when a channel already has an active
// backfill.
type JobConflictError struct {
	Message string `json:"message"`
	// JobID is the active job.
	JobID int64 `json:"job_id"`
}

// Document is a document's metadata. StoredPath is relative to the storage
// root.
type Document struct {
	ID         int64 `json:"id" example:"42"`
	ChannelID  int64 `json:"channel_id" example:"1234567890"`
	MessageID  int64 `json:"message_id" example:"1500"`
	DocumentID int64 `json:"document_id"`
	// OriginalFileName is the untrusted name from Telegram, for display.
	OriginalFileName string `json:"original_file_name,omitempty"`
	MimeType         string `json:"mime_type" example:"application/pdf"`
	SizeBytes        int64  `json:"size_bytes"`
	Status           string `json:"status" enums:"queued,downloading,done,skipped,failed,evicted"`
	// SkipReason says why a skipped document is not downloaded.
	SkipReason string `json:"skip_reason,omitempty" example:"noforwards_channel"`
	// LastError is the failure reason and error class.
	LastError string `json:"last_error,omitempty" example:"max_attempts: telegram:FILE_REFERENCE_EXPIRED"`
	Attempts  int    `json:"attempts"`
	// StoredPath is relative to the storage root.
	StoredPath string `json:"stored_path,omitempty" example:"1234567890/1500-987654321.pdf"`
	// SHA256 is the hex SHA-256 of the stored file.
	SHA256        string     `json:"sha256,omitempty"`
	NextAttemptAt time.Time  `json:"next_attempt_at"`
	DownloadedAt  *time.Time `json:"downloaded_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

// DocumentList is a page of documents, newest first.
type DocumentList struct {
	Documents []Document `json:"documents"`
	// NextCursor, when present, is the cursor of the next page.
	NextCursor int64 `json:"next_cursor,omitempty"`
}
