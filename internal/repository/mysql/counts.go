package mysql

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// The counts below feed the queue gauges. Each is one grouped COUNT over an
// index whose first column is the status (ix_documents_status_id,
// ix_jobs_status_id); the metrics layer caches the result, so a scrape
// never queries MySQL more often than its cache allows.

// CountDocumentsByStatus returns the number of documents in each status
// that has any.
func (s *DocumentStore) CountDocumentsByStatus(ctx context.Context) (map[string]int64, error) {
	counts, err := countByStatus(ctx, s.db, "SELECT status, COUNT(*) FROM documents GROUP BY status")
	if err != nil {
		return nil, fmt.Errorf("counting documents by status: %w", err)
	}
	return counts, nil
}

// CountJobsByStatus returns the number of jobs in each status that has
// any.
func (s *JobStore) CountJobsByStatus(ctx context.Context) (map[service.JobStatus]int64, error) {
	counts, err := countByStatus(ctx, s.db, "SELECT status, COUNT(*) FROM jobs GROUP BY status")
	if err != nil {
		return nil, fmt.Errorf("counting jobs by status: %w", err)
	}
	out := make(map[service.JobStatus]int64, len(counts))
	for status, n := range counts {
		out[service.JobStatus(status)] = n
	}
	return out, nil
}

// CountPendingGapChannels returns the number of enabled channels with a
// pending range of missed messages, the channels PendingGapChannels lists.
func (s *JobStore) CountPendingGapChannels(ctx context.Context) (int64, error) {
	var n int64
	if err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM channels WHERE enabled AND pending_gap_to_message_id IS NOT NULL",
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("counting pending gaps: %w", err)
	}
	return n, nil
}

func countByStatus(ctx context.Context, db *sql.DB, query string) (_ map[string]int64, err error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := rows.Close(); err == nil {
			err = cerr
		}
	}()
	counts := map[string]int64{}
	for rows.Next() {
		var (
			status string
			n      int64
		)
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		counts[status] = n
	}
	return counts, rows.Err()
}
