package apiservice

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/iotexproject/iotex-analyser-api/api"
	"github.com/iotexproject/iotex-analyser-api/db"
	"github.com/stretchr/testify/require"
)

// legacyActionHistoryQuery is the GetActionHistory query before the date
// bounds were added. The integration tests use it as the reference result.
const legacyActionHistoryQuery = `SELECT sum(num_actions) as sum, to_char(date_time, 'YYYY-MM-DD"T"HH24:MI:SS"Z"') as date
		FROM (
			SELECT num_actions, date_trunc(?, timestamp) AT TIME ZONE 'UTC' as date_time
			FROM block
			WHERE "timestamp" > ? AND "timestamp" <= ?
		) AS b
		GROUP BY date_time`

type actionHistoryRow struct {
	Sum  uint64
	Date string
}

func legacyActionHistory(t *testing.T, interval, start, end string) ([]actionHistoryRow, error) {
	t.Helper()
	var rows []actionHistoryRow
	err := db.DB().Raw(legacyActionHistoryQuery, interval, start, end).Scan(&rows).Error
	sort.Slice(rows, func(i, j int) bool { return rows[i].Date < rows[j].Date })
	return rows, err
}

// latestBlockTime returns the newest block timestamp, so the test ranges hit
// data on whichever database ITEST_DB_* points at.
func latestBlockTime(t *testing.T) time.Time {
	t.Helper()
	var latest time.Time
	require.NoError(t, db.DB().Raw(`SELECT max("timestamp") FROM block`).Row().Scan(&latest))
	require.False(t, latest.IsZero(), "block table is empty")
	return latest.UTC()
}

func TestActionHistory_Integration_MatchesLegacyQuery(t *testing.T) {
	setupRealPG(t)
	svc := &ChainService{}
	latest := latestBlockTime(t)
	const layout = "2006-01-02 15:04:05"
	midDayEnd := latest.Add(-90 * time.Minute).Truncate(time.Second)
	midDayStart := midDayEnd.Add(-14*24*time.Hour + 7*time.Hour + 13*time.Minute)

	ranges := []struct{ name, start, end string }{
		{"24h", latest.Add(-24 * time.Hour).Format(layout), latest.Format(layout)},
		{"14d mid-day", midDayStart.Format(layout), midDayEnd.Format(layout)},
		{"date only", latest.AddDate(0, 0, -3).Format("2006-01-02"), latest.AddDate(0, 0, -1).Format("2006-01-02")},
		{"same date only", latest.AddDate(0, 0, -1).Format("2006-01-02"), latest.AddDate(0, 0, -1).Format("2006-01-02")},
		{"RFC3339 Z", midDayEnd.Add(-36 * time.Hour).Format(time.RFC3339), midDayEnd.Format(time.RFC3339)},
		// timestamp (without time zone) input ignores the offset, in both queries.
		{"RFC3339 offset", midDayEnd.Add(-36*time.Hour).Format("2006-01-02T15:04:05") + "+08:00", midDayEnd.Format("2006-01-02T15:04:05") + "-05:00"},
		{"fractional seconds", midDayEnd.Add(-5*time.Hour).Format(layout) + ".250", midDayEnd.Format(layout) + ".999999"},
		{"end at midnight", latest.AddDate(0, 0, -2).Format("2006-01-02") + " 12:00:00", latest.AddDate(0, 0, -1).Format("2006-01-02") + " 00:00:00"},
		{"start after end", midDayEnd.Format(layout), midDayEnd.Add(-time.Hour).Format(layout)},
	}
	for _, r := range ranges {
		for _, interval := range []string{"minute", "hour", "day", ""} {
			t.Run(r.name+"/"+interval, func(t *testing.T) {
				resp, err := svc.GetActionHistory(context.Background(), &api.GetActionHistoryRequest{
					StartTime: r.start, EndTime: r.end, Interval: interval,
				})
				require.NoError(t, err)
				legacyInterval := interval
				if legacyInterval == "" {
					legacyInterval = "hour"
				}
				want, err := legacyActionHistory(t, legacyInterval, r.start, r.end)
				require.NoError(t, err)

				got := make([]actionHistoryRow, 0, len(resp.Data))
				for _, p := range resp.Data {
					got = append(got, actionHistoryRow{Sum: p.Sum, Date: p.Date})
				}
				require.True(t, sort.SliceIsSorted(got, func(i, j int) bool { return got[i].Date < got[j].Date }),
					"rows must be in ascending time order")
				if len(want) == 0 {
					require.Empty(t, got)
				} else {
					require.Equal(t, want, got)
				}
			})
		}
	}
}

func TestActionHistory_Integration_InvalidInputStillFails(t *testing.T) {
	setupRealPG(t)
	svc := &ChainService{}
	valid := latestBlockTime(t).Format("2006-01-02 15:04:05")
	for _, tc := range []struct{ name, start, end string }{
		{"empty start", "", valid},
		{"empty end", valid, ""},
		{"both empty", "", ""},
		{"garbage start", "not-a-time", valid},
		{"garbage end", valid, "2026-13-45"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, legacyErr := legacyActionHistory(t, "hour", tc.start, tc.end)
			require.Error(t, legacyErr, "the legacy query rejects this input")
			_, err := svc.GetActionHistory(context.Background(), &api.GetActionHistoryRequest{
				StartTime: tc.start, EndTime: tc.end, Interval: "hour",
			})
			require.Error(t, err)
		})
	}
}

// TestActionHistory_Integration_UsesDateIndex needs a block table big enough
// that the planner prefers an index scan for short ranges (any mainnet or
// testnet replica is).
func TestActionHistory_Integration_UsesDateIndex(t *testing.T) {
	setupRealPG(t)
	latest := latestBlockTime(t)
	const layout = "2006-01-02 15:04:05"
	for _, d := range []time.Duration{24 * time.Hour, 14 * 24 * time.Hour} {
		start, end := latest.Add(-d).Format(layout), latest.Format(layout)
		var lines []string
		rows, err := db.DB().Raw("EXPLAIN "+actionHistoryQuery, "hour", start, end, start, end).Rows()
		require.NoError(t, err)
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			lines = append(lines, line)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		plan := strings.Join(lines, "\n")
		require.NotContains(t, plan, "Seq Scan on block", "range %s:\n%s", d, plan)
		require.Contains(t, plan, "Index", "range %s:\n%s", d, plan)
	}
}

// TestActionHistory_Integration_NoGenericPlan repeats the call on a single
// connection, past the five custom plans after which PostgreSQL would
// otherwise switch the cached prepared statement to a generic plan.
// pg_prepared_statements is per session, so point ITEST_DB_* straight at
// PostgreSQL, not at a transaction-pooling pgbouncer.
func TestActionHistory_Integration_NoGenericPlan(t *testing.T) {
	setupRealPG(t)
	sqlDB, err := db.DB().DB()
	require.NoError(t, err)
	stats := sqlDB.Stats()
	sqlDB.SetMaxOpenConns(1)
	defer sqlDB.SetMaxOpenConns(stats.MaxOpenConnections)

	latest := latestBlockTime(t)
	const layout = "2006-01-02 15:04:05"
	svc := &ChainService{}
	for i := 0; i < 8; i++ {
		_, err := svc.GetActionHistory(context.Background(), &api.GetActionHistoryRequest{
			StartTime: latest.Add(-14 * 24 * time.Hour).Format(layout),
			EndTime:   latest.Format(layout),
			Interval:  "hour",
		})
		require.NoError(t, err)
	}
	var generic, custom int64
	require.NoError(t, db.DB().Raw(`SELECT coalesce(sum(generic_plans), 0), coalesce(sum(custom_plans), 0)
		FROM pg_prepared_statements WHERE statement LIKE '%"timestamp"::date >= CAST%'
		AND statement NOT LIKE '%pg_prepared_statements%'`).Row().Scan(&generic, &custom))
	require.Zero(t, generic, "generic plans used")
	require.GreaterOrEqual(t, custom, int64(8), "custom plans")
}
