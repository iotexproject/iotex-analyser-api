package apiservice

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/iotexproject/iotex-analyser-api/api"
	"github.com/iotexproject/iotex-analyser-api/db"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

type legacyPeak struct {
	NumActions  sql.NullString
	BlockHeight uint64
}

// legacyPeakTps runs the GetPeakTps query from before the cache.
func legacyPeakTps(t *testing.T) legacyPeak {
	t.Helper()
	var p legacyPeak
	require.NoError(t, db.DB().Raw(
		"SELECT (SELECT max(block_height) FROM block) AS block_height, (SELECT round(max(num_actions)::NUMERIC/5,2)::text FROM block) AS num_actions",
	).Scan(&p).Error)
	return p
}

// requireBetweenLegacy checks a response against legacy snapshots taken just
// before and after it, so the test also holds on a database that is indexing.
func requireBetweenLegacy(before, after legacyPeak, resp *api.GetPeakTpsResponse) error {
	if resp.BlockHeight < before.BlockHeight || resp.BlockHeight > after.BlockHeight {
		return fmt.Errorf("block_height %d not in [%d, %d]", resp.BlockHeight, before.BlockHeight, after.BlockHeight)
	}
	got, err := decimal.NewFromString(resp.NumActions)
	if err != nil {
		return fmt.Errorf("num_actions %q: %w", resp.NumActions, err)
	}
	lo, err := decimal.NewFromString(before.NumActions.String)
	if err != nil {
		return err
	}
	hi, err := decimal.NewFromString(after.NumActions.String)
	if err != nil {
		return err
	}
	if got.LessThan(lo) || got.GreaterThan(hi) || got.StringFixed(2) != resp.NumActions {
		return fmt.Errorf("num_actions %q not in [%s, %s]", resp.NumActions, before.NumActions.String, after.NumActions.String)
	}
	return nil
}

func TestPeakTps_Integration_MatchesLegacyQuery(t *testing.T) {
	setupRealPG(t)
	svc := &ChainService{}
	for i := 0; i < 3; i++ { // first call fills the cache, later ones read the tail
		before := legacyPeakTps(t)
		resp, err := svc.GetPeakTps(context.Background(), &api.GetPeakTpsRequest{})
		require.NoError(t, err)
		require.NoError(t, requireBetweenLegacy(before, legacyPeakTps(t), resp))
	}
	// Concurrent calls share the cache (run with -race).
	before := legacyPeakTps(t)
	var wg sync.WaitGroup
	resps := make(chan *api.GetPeakTpsResponse, 8)
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := svc.GetPeakTps(context.Background(), &api.GetPeakTpsRequest{})
			errs <- err
			resps <- resp
		}()
	}
	wg.Wait()
	close(errs)
	close(resps)
	after := legacyPeakTps(t)
	for err := range errs {
		require.NoError(t, err)
	}
	for resp := range resps {
		require.NoError(t, requireBetweenLegacy(before, after, resp))
	}
}

func TestPeakTps_Integration_TextMatchesPostgres(t *testing.T) {
	setupRealPG(t)
	var rows []struct {
		N    int64
		Text string
	}
	require.NoError(t, db.DB().Raw(`SELECT n, round(n::NUMERIC/5,2)::text AS text FROM generate_series(0, 32767) AS n`).Scan(&rows).Error)
	require.Len(t, rows, 32768)
	for _, r := range rows {
		require.Equal(t, r.Text, peakTpsText(r.N), "n=%d", r.N)
	}
}

// TestPeakTps_Integration_Incremental runs the cache against its own scratch
// table, so ITEST_DB_* must allow CREATE TABLE (it skips otherwise).
func TestPeakTps_Integration_Incremental(t *testing.T) {
	setupRealPG(t)
	table := fmt.Sprintf("peak_tps_itest_%d", time.Now().UnixNano())
	if err := db.DB().Exec(fmt.Sprintf(`CREATE TABLE %s (block_height bigint PRIMARY KEY, num_actions int2 NOT NULL)`, table)).Error; err != nil {
		t.Skipf("cannot create scratch table: %v", err)
	}
	defer db.DB().Exec(fmt.Sprintf(`DROP TABLE IF EXISTS %s`, table))
	insert := func(height int64, numActions int) {
		t.Helper()
		require.NoError(t, db.DB().Exec(fmt.Sprintf(`INSERT INTO %s VALUES (?, ?)`, table), height, numActions).Error)
	}
	insertRange := func(from, to int64, skip ...int64) {
		t.Helper()
		require.NoError(t, db.DB().Exec(fmt.Sprintf(
			`INSERT INTO %s SELECT h, (h %% 10)::int2 FROM generate_series(?::bigint, ?::bigint) AS h WHERE h <> ALL(?::bigint[])`, table),
			from, to, pqInt64Array(skip)).Error)
	}
	c := newPeakCache(table)
	check := func(wantPeak int64, wantTip uint64) {
		t.Helper()
		peak, tip, err := c.get(context.Background(), db.DB())
		require.NoError(t, err)
		require.True(t, peak.Valid)
		require.Equal(t, wantPeak, peak.Int64)
		require.Equal(t, wantTip, tip)
	}

	// Empty table: no peak, height 0.
	peak, tip, err := c.get(context.Background(), db.DB())
	require.NoError(t, err)
	require.False(t, peak.Valid)
	require.Zero(t, tip)

	// The peak is in block 0, and block 1700 is missing for now.
	insert(0, 50)
	insertRange(1, 2000, 1700)
	check(50, 2000)
	require.Equal(t, int64(2000-peakTpsSettleLag), c.upTo)

	insert(2001, 60) // a new block beats the peak
	check(60, 2001)

	insert(1700, 70) // a late row within the lag still counts
	check(70, 2001)

	// A jump of more than the lag: every new row is still read once, and the
	// peak stays cached after its block falls below the cursor.
	insertRange(2002, 5000, 3000)
	insert(3000, 80)
	check(80, 5000)
	require.Equal(t, int64(5000-peakTpsSettleLag), c.upTo)
	check(80, 5000)

	// A failed call leaves the cache as it was.
	require.NoError(t, db.DB().Exec(fmt.Sprintf(`DROP TABLE %s`, table)).Error)
	_, _, err = c.get(context.Background(), db.DB())
	require.Error(t, err)
	require.Equal(t, int64(5000-peakTpsSettleLag), c.upTo)
	require.Equal(t, int64(80), c.peak.Int64)
}

func pqInt64Array(v []int64) string {
	s := "{"
	for i, n := range v {
		if i > 0 {
			s += ","
		}
		s += fmt.Sprint(n)
	}
	return s + "}"
}
