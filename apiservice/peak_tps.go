package apiservice

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// peakTpsSettleLag is how far behind the tip the cache cursor stays. Blocks
// above the cursor are read again on every call, so a row committed out of
// height order (a backfilled gap, say) still counts. 720 blocks is about an
// hour of chain.
const peakTpsSettleLag = 720

// peakCache keeps the running max(num_actions) of a block table so the
// all-time peak doesn't need a full scan per call: after the first call only
// the blocks above the cursor are read, through the primary key. Block rows
// don't change once written, so folding any row seen into the max is safe.
type peakCache struct {
	table string        // a fixed table name, never user input
	lock  chan struct{} // one slot; a waiting caller still honours its ctx
	upTo  int64         // peak covers every row with block_height <= upTo
	peak  sql.NullInt64 // NULL until a row has been seen
}

func newPeakCache(table string) *peakCache {
	return &peakCache{table: table, lock: make(chan struct{}, 1), upTo: -1}
}

var allTimePeak = newPeakCache("block")

// get returns max(num_actions) over all rows and the current max(block_height).
// The peak is NULL when the table is empty. A failed call leaves the cache as
// it was.
func (c *peakCache) get(ctx context.Context, gormDB *gorm.DB) (sql.NullInt64, uint64, error) {
	select {
	case c.lock <- struct{}{}:
	case <-ctx.Done():
		return sql.NullInt64{}, 0, ctx.Err()
	}
	defer func() { <-c.lock }()

	gdb := gormDB.WithContext(ctx)
	var tip, tailMax sql.NullInt64
	if err := gdb.Raw(fmt.Sprintf(`SELECT max(block_height) FROM %s`, c.table)).Row().Scan(&tip); err != nil {
		return sql.NullInt64{}, 0, err
	}
	nextUpTo := c.upTo
	if tip.Valid && tip.Int64-peakTpsSettleLag > nextUpTo {
		nextUpTo = tip.Int64 - peakTpsSettleLag
	}
	if err := gdb.Raw(fmt.Sprintf(`SELECT max(num_actions) FROM %s WHERE block_height > ?`, c.table), c.upTo).Row().Scan(&tailMax); err != nil {
		return sql.NullInt64{}, 0, err
	}
	c.peak = maxNullInt64(c.peak, tailMax)
	c.upTo = nextUpTo
	var height uint64
	if tip.Valid && tip.Int64 > 0 {
		height = uint64(tip.Int64)
	}
	return c.peak, height, nil
}

func maxNullInt64(a, b sql.NullInt64) sql.NullInt64 {
	if !a.Valid || (b.Valid && b.Int64 > a.Int64) {
		return b
	}
	return a
}

// peakTpsText formats num_actions per 5-second block as TPS the way
// round(n::NUMERIC/5, 2)::text does.
func peakTpsText(numActions int64) string {
	return decimal.NewFromInt(numActions).Div(decimal.NewFromInt(5)).StringFixed(2)
}
