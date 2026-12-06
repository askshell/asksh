package session

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRecordAndSummarizeUsage(t *testing.T) {
	r := require.New(t)
	store := openTestStore(t)

	// Verify usage table is not created until lazily migrated, then created on first call.
	var tableCount int
	r.NoError(store.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='usage'`).Scan(&tableCount))
	r.Equal(0, tableCount)

	ts := time.Date(2026, 12, 6, 13, 0, 0, 0, time.UTC)
	records := []UsageRecord{
		{
			SessionID:        "study-room-f",
			Model:            "claude-sonnet-4-20250514",
			Provider:         "anthropic",
			PromptTokens:     1200,
			CompletionTokens: 300,
			CachedTokens:     400,
			CostUSD:          0.0072,
			CreatedAt:        ts,
		},
		{
			SessionID:        "study-room-f",
			Model:            "gemini-2.5-flash",
			Provider:         "gemini",
			PromptTokens:     800,
			CompletionTokens: 200,
			CachedTokens:     100,
			CostUSD:          0.0008,
		},
		{
			SessionID:        "blanket-fort",
			Model:            "gpt-4o-mini",
			Provider:         "openai",
			PromptTokens:     500,
			CompletionTokens: 150,
			CachedTokens:     0,
			CostUSD:          0.0002,
			CreatedAt:        ts.Add(time.Minute),
		},
	}

	for _, rec := range records {
		r.NoError(store.RecordUsage(rec))
	}

	r.NoError(store.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='usage'`).Scan(&tableCount))
	r.Equal(1, tableCount)

	tests := map[string]struct {
		sessionID string
		total     bool
		want      UsageSummary
	}{
		"study room session": {
			sessionID: "study-room-f",
			want: UsageSummary{
				PromptTokens:     2000,
				CompletionTokens: 500,
				CachedTokens:     500,
				TotalTokens:      2500,
				CostUSD:          0.0080,
				RequestCount:     2,
			},
		},
		"blanket fort session": {
			sessionID: "blanket-fort",
			want: UsageSummary{
				PromptTokens:     500,
				CompletionTokens: 150,
				CachedTokens:     0,
				TotalTokens:      650,
				CostUSD:          0.0002,
				RequestCount:     1,
			},
		},
		"unknown session returns empty summary": {
			sessionID: "pillow-town",
			want:      UsageSummary{},
		},
		"total across all sessions": {
			total: true,
			want: UsageSummary{
				PromptTokens:     2500,
				CompletionTokens: 650,
				CachedTokens:     500,
				TotalTokens:      3150,
				CostUSD:          0.0082,
				RequestCount:     3,
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			var got UsageSummary
			var err error
			if tc.total {
				got, err = store.TotalUsage()
			} else {
				got, err = store.SessionUsage(tc.sessionID)
			}
			r.NoError(err)
			r.Equal(tc.want.PromptTokens, got.PromptTokens)
			r.Equal(tc.want.CompletionTokens, got.CompletionTokens)
			r.Equal(tc.want.CachedTokens, got.CachedTokens)
			r.Equal(tc.want.TotalTokens, got.TotalTokens)
			r.Equal(tc.want.RequestCount, got.RequestCount)
			r.InDelta(tc.want.CostUSD, got.CostUSD, 1e-9)
		})
	}
}

func TestUsageNilStoreAndLazyMigrationOnRead(t *testing.T) {
	r := require.New(t)

	var nilStore *Store
	r.Error(nilStore.RecordUsage(UsageRecord{SessionID: "troy", PromptTokens: 10}))
	r.Error(migrateUsage(nil))

	sum, err := nilStore.SessionUsage("troy")
	r.NoError(err)
	r.Equal(UsageSummary{}, sum)

	total, err := nilStore.TotalUsage()
	r.NoError(err)
	r.Equal(UsageSummary{}, total)

	store, err := Open(filepath.Join(t.TempDir(), "usage-lazy.db"))
	r.NoError(err)
	defer func() {
		r.NoError(store.Close())
	}()

	got, err := store.SessionUsage("abed")
	r.NoError(err)
	r.Equal(UsageSummary{}, got)

	gotTotal, err := store.TotalUsage()
	r.NoError(err)
	r.Equal(UsageSummary{}, gotTotal)
}
