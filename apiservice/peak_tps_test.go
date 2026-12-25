package apiservice

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPeakTpsText(t *testing.T) {
	for n, want := range map[int64]string{0: "0.00", 1: "0.20", 4: "0.80", 5: "1.00", 37: "7.40", 1234: "246.80", 32767: "6553.40"} {
		require.Equal(t, want, peakTpsText(n), "n=%d", n)
	}
}

func TestMaxNullInt64(t *testing.T) {
	null := sql.NullInt64{}
	v := func(n int64) sql.NullInt64 { return sql.NullInt64{Int64: n, Valid: true} }
	require.Equal(t, null, maxNullInt64(null, null))
	require.Equal(t, v(3), maxNullInt64(null, v(3)))
	require.Equal(t, v(3), maxNullInt64(v(3), null))
	require.Equal(t, v(5), maxNullInt64(v(3), v(5)))
	require.Equal(t, v(5), maxNullInt64(v(5), v(3)))
	require.Equal(t, v(0), maxNullInt64(null, v(0)))
}

func TestPeakCacheWaitHonoursContext(t *testing.T) {
	c := newPeakCache("block")
	c.lock <- struct{}{} // another call holds the lock
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := c.get(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)
}
