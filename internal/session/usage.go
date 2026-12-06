package session

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// UsageRecord captures token consumption and cost for a single LLM call.
type UsageRecord struct {
	SessionID        string
	Model            string
	Provider         string
	PromptTokens     int
	CompletionTokens int
	CachedTokens     int
	CostUSD          float64
	CreatedAt        time.Time
}

// UsageSummary aggregates token consumption and cost across recorded LLM calls.
type UsageSummary struct {
	PromptTokens     int
	CompletionTokens int
	CachedTokens     int
	TotalTokens      int
	CostUSD          float64
	RequestCount     int
}

// migrateUsage ensures the usage table and its session index exist.
func migrateUsage(db *sql.DB) error {
	if db == nil {
		return errors.New("usage database is nil")
	}
	const schema = `
CREATE TABLE IF NOT EXISTS usage (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	provider TEXT NOT NULL DEFAULT '',
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	cached_tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_usage_session ON usage(session_id, created_at);
`
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("migrating usage schema: %w", err)
	}
	return nil
}

// RecordUsage inserts a token/cost record for an LLM request.
func (s *Store) RecordUsage(rec UsageRecord) error {
	if s == nil || s.db == nil {
		return errors.New("session store is not open")
	}
	if err := migrateUsage(s.db); err != nil {
		return err
	}

	createdAt := rec.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}

	_, err := s.db.Exec(
		`INSERT INTO usage (session_id, model, provider, prompt_tokens, completion_tokens, cached_tokens, cost_usd, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.SessionID,
		rec.Model,
		rec.Provider,
		rec.PromptTokens,
		rec.CompletionTokens,
		rec.CachedTokens,
		rec.CostUSD,
		createdAt.Unix(),
	)
	if err != nil {
		return fmt.Errorf("inserting usage record: %w", err)
	}
	return nil
}

// SessionUsage returns aggregated token and cost totals for sessionID.
func (s *Store) SessionUsage(sessionID string) (UsageSummary, error) {
	if s == nil || s.db == nil {
		return UsageSummary{}, nil
	}
	if err := migrateUsage(s.db); err != nil {
		return UsageSummary{}, err
	}
	return summarizeUsage(s.db, `WHERE session_id = ?`, sessionID)
}

// TotalUsage returns aggregated token and cost totals across all recorded requests.
func (s *Store) TotalUsage() (UsageSummary, error) {
	if s == nil || s.db == nil {
		return UsageSummary{}, nil
	}
	if err := migrateUsage(s.db); err != nil {
		return UsageSummary{}, err
	}
	return summarizeUsage(s.db, "")
}

func summarizeUsage(db *sql.DB, where string, args ...any) (UsageSummary, error) {
	query := `SELECT
		COALESCE(SUM(prompt_tokens), 0),
		COALESCE(SUM(completion_tokens), 0),
		COALESCE(SUM(cached_tokens), 0),
		COALESCE(SUM(cost_usd), 0),
		COUNT(*)
		FROM usage`
	if where != "" {
		query += " " + where
	}

	var sum UsageSummary
	err := db.QueryRow(query, args...).Scan(
		&sum.PromptTokens,
		&sum.CompletionTokens,
		&sum.CachedTokens,
		&sum.CostUSD,
		&sum.RequestCount,
	)
	if err != nil {
		return UsageSummary{}, fmt.Errorf("querying usage summary: %w", err)
	}
	sum.TotalTokens = sum.PromptTokens + sum.CompletionTokens
	return sum, nil
}
