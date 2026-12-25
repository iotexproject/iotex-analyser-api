package actions

import (
	"context"
	"fmt"
	"time"

	"github.com/iotexproject/iotex-analyser-api/common"
	"github.com/iotexproject/iotex-analyser-api/db"
)

// GetBlockTimes returns the block times
func GetBlockTimes() (time.Time, time.Time, error) {
	db := db.DB()
	var result struct {
		MinTime time.Time
		MaxTime time.Time
	}
	query := "select (select timestamp min_time from block order by block_height asc limit 1), (select timestamp max_time from block order by block_height desc limit 1)"
	if err := db.Raw(query).Scan(&result).Error; err != nil {
		return time.Time{}, time.Time{}, err
	}
	return result.MinTime, result.MaxTime, nil
}

func GetBlockStatsByDate(unixtime int64) (minBlkHeight uint64, maxBlkHeight uint64, totalSize uint64, err error) {
	db := db.DB()
	date := time.Unix(unixtime, 0).Format("2006-01-02")
	var result struct {
		MinBlkHeight uint64
		MaxBlkHeight uint64
		TotalSize    uint64
	}
	//use timestamp index to get the block height
	query := fmt.Sprintf("select min(b.block_height) min_blk_height,max(b.block_height) max_blk_height,sum(bm.block_size) total_size from block b inner join block_meta bm using(block_height) where timestamp::date='%s'::date", date)
	if err := db.Raw(query).Scan(&result).Error; err != nil {
		return 0, 0, 0, err
	}
	return result.MinBlkHeight, result.MaxBlkHeight, result.TotalSize, nil
}

func fromUnixTime(unixtime uint64) string {
	return time.Unix(int64(unixtime), 0).UTC().Format("2006-01-02 15:04:05")
}

func getHeightByDate(unixtime uint64) (minBlkHeight uint64, maxBlkHeight uint64, err error) {
	db := db.DB()
	date := time.Unix(int64(unixtime), 0).Format("2006-01-02")
	var result struct {
		MinBlkHeight uint64
		MaxBlkHeight uint64
	}
	//use timestamp index to get the block height
	query := fmt.Sprintf("select min(block_height) min_blk_height,max(block_height) max_blk_height from block_action_partition where timestamp::date='%s'::date group by timestamp::date", date)
	if err := db.Raw(query).Scan(&result).Error; err != nil {
		return 0, 0, err
	}
	return result.MinBlkHeight, result.MaxBlkHeight, nil
}

func GetActionCountByAddress(ctx context.Context, addr string, sender string, recipient string, actionType string, startTime string, endTime string) (int64, error) {
	// Build filter conditions
	filterSQL, filterArgs := buildAddressFilterConditions(sender, recipient, actionType, startTime, endTime)
	return countActionsByAddress(ctx, addr, filterSQL, filterArgs)
}

func countActionsByAddress(ctx context.Context, addr string, filterSQL string, filterArgs []interface{}) (int64, error) {
	var count int64
	db := db.DB()
	query := fmt.Sprintf("select (SELECT count(*) FROM block_action_partition a WHERE a.sender=?%s)+(SELECT count(*) FROM block_action_partition a WHERE a.recipient=?%s)+(SELECT count(*) FROM block_action_partition a WHERE a.contract_address=?%s)", filterSQL, filterSQL, filterSQL)
	args := []interface{}{addr}
	args = append(args, filterArgs...)
	args = append(args, addr)
	args = append(args, filterArgs...)
	args = append(args, addr)
	args = append(args, filterArgs...)
	if err := db.WithContext(ctx).Raw(query, args...).Scan(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func buildAddressFilterConditions(sender, recipient, actionType, startTime, endTime string) (string, []interface{}) {
	var conditions string
	var args []interface{}
	if sender != "" {
		conditions += " AND a.sender=?"
		args = append(args, sender)
	}
	if recipient != "" {
		conditions += " AND a.recipient=?"
		args = append(args, recipient)
	}
	if actionType != "" {
		conditions += " AND a.action_type=?"
		args = append(args, actionType)
	}
	if startTime != "" && endTime != "" {
		conditions += " AND a.id IN (SELECT ba.id FROM block_action_partition ba JOIN block bl ON bl.block_height=ba.block_height WHERE bl.timestamp BETWEEN ? AND ?)"
		args = append(args, startTime, endTime)
	}
	return conditions, args
}

// GetActionInfoByAddress returns one page of an address's actions, newest first.
//
// Fetching the page in a single query makes Postgres read every matching row of the
// address before it can sort by id and keep the newest ones (only single-column
// indexes exist), so the cost grows with the address's total history: ~13s cold for a
// 1.2M-action address and ~25s for the 54M-action reward pool. Instead the page is
// collected range by range from the newest block_height backwards; each range prunes
// down to a few block_action_partition partitions, and busy addresses usually fill the
// page from the newest one.
func GetActionInfoByAddress(ctx context.Context, addr string, skip, first uint64, sender string, recipient string, actionType string, startTime string, endTime string) ([]*ActionInfo, error) {
	filterSQL, filterArgs := buildAddressFilterConditions(sender, recipient, actionType, startTime, endTime)
	ranges := []blockRange{{}}
	if tip, err := getLatestBlockHeight(ctx); err == nil {
		ranges = addressBlockRanges(tip, actionPartitionStep)
	}
	count := func(r blockRange) (uint64, error) {
		rangeSQL, rangeArgs := r.conditions(filterSQL, filterArgs)
		n, err := countActionsByAddress(ctx, addr, rangeSQL, rangeArgs)
		return uint64(n), err
	}
	fetch := func(r blockRange, skip, first uint64) ([]*ActionInfo, error) {
		rangeSQL, rangeArgs := r.conditions(filterSQL, filterArgs)
		return queryActionInfoByAddress(ctx, addr, rangeSQL, rangeArgs, skip, first)
	}
	return pageAcrossRanges(ranges, skip, first, count, fetch)
}

func queryActionInfoByAddress(ctx context.Context, addr string, filterSQL string, filterArgs []interface{}, skip, first uint64) ([]*ActionInfo, error) {
	var actionInfos []*ActionInfo
	db := db.DB()
	query := fmt.Sprintf(`SELECT b.act_hash,b.act_type,b.sender,b.recipient,b.amount,b.gas_price*r.gas_consumed as gas_fee,b.gas_price,r.gas_consumed,b.nonce,r.status,b.contract_address,b.blk_height,blk.block_hash blk_hash,blk.timestamp,COALESCE(m."methodName",m.bytecode,substring(ae.data::text from 3 for 8),'') as method_name FROM (select * from (SELECT a.id,a.action_hash act_hash,a.action_type act_type,a.sender,a.recipient,a.amount,a.block_height blk_height,a.gas_price,a.nonce,a.contract_address FROM block_action_partition a where a.sender=?%s union all SELECT a.id,a.action_hash act_hash,a.action_type act_type,a.sender,a.recipient,a.amount,a.block_height blk_height,a.gas_price,a.nonce,a.contract_address FROM block_action_partition a where a.recipient=?%s union all SELECT a.id,a.action_hash act_hash,a.action_type act_type,a.sender,a.recipient,a.amount,a.block_height blk_height,a.gas_price,a.nonce,a.contract_address FROM block_action_partition a where a.contract_address=?%s)tmp order by id desc limit ? offset ?) b LEFT JOIN block blk ON blk.block_height=b.blk_height LEFT JOIN block_receipts r ON r.action_hash=b.act_hash LEFT JOIN action_execution ae ON ae.action_hash=b.act_hash LEFT JOIN method_bytes m ON substring(ae.data::text from 3 for 8)=m.bytecode ORDER BY b.id DESC`, filterSQL, filterSQL, filterSQL)
	args := []interface{}{addr}
	args = append(args, filterArgs...)
	args = append(args, addr)
	args = append(args, filterArgs...)
	args = append(args, addr)
	args = append(args, filterArgs...)
	args = append(args, first, skip)
	if err := db.WithContext(ctx).Raw(query, args...).Scan(&actionInfos).Error; err != nil {
		return nil, err
	}
	return actionInfos, nil
}

func GetActionCountByDates(startDate, endDate uint64) (int64, error) {
	var count int64
	db := db.DB()
	startHeight, _, err := getHeightByDate(startDate)
	if err != nil {
		return 0, err
	}
	_, endHeight, err := getHeightByDate(endDate)
	if err != nil {
		return 0, err
	}
	query := "SELECT count(*) FROM block_action_partition a left join block b on b.block_height=a.block_height where b.block_height>=? and b.block_height<=? and b.timestamp>=? and b.timestamp<=?"
	if err := db.Raw(query, startHeight, endHeight, fromUnixTime(startDate), fromUnixTime(endDate)).Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func GetActionInfoByDates(startDate, endDate uint64, skip, first uint64) ([]*ActionInfo, error) {
	var actionInfos []*ActionInfo
	db := db.DB()
	startHeight, _, err := getHeightByDate(startDate)
	if err != nil {
		return nil, err
	}
	_, endHeight, err := getHeightByDate(endDate)
	if err != nil {
		return nil, err
	}
	query := "SELECT a.action_hash act_hash,a.action_type act_type,a.sender,a.recipient,a.amount,a.gas_price*r.gas_consumed as gas_fee,a.block_height blk_height,b.block_hash blk_hash,b.timestamp FROM block_action_partition a left join block b on b.block_height=a.block_height left join block_receipts r on r.action_hash=a.action_hash where b.block_height>=? and b.block_height<=? and b.timestamp>=? and b.timestamp<=? order by a.id asc limit ? offset ?"
	if err := db.Raw(query, startHeight, endHeight, fromUnixTime(startDate), fromUnixTime(endDate), first, skip).Scan(&actionInfos).Error; err != nil {
		return nil, err
	}
	return actionInfos, nil
}

// GetActionInfoByHash returns the action with the given hash. It returns
// common.ErrActionNotExist only when the query ran to completion and produced
// no row; a failed read is returned as is. gorm's Scan does not look at
// rows.Err() when the first rows.Next() is false, so a driver that reports a
// read failure there (statement timeout, recovery conflict, lost connection)
// would be indistinguishable from an empty result. The rows are therefore
// iterated explicitly.
func GetActionInfoByHash(actHash string) (*ActionInfo, error) {
	db := db.DB()

	query := "SELECT a.action_hash act_hash,a.action_type act_type,a.sender,a.recipient,a.amount,a.gas_price*r.gas_consumed as gas_fee,a.gas_price gas_price,a.gas_limit gas_limit,r.gas_consumed gas_consumed,a.nonce,r.status,a.contract_address,COALESCE(r.execution_revert_msg,'') as execution_revert_msg,a.chain_id,a.block_height blk_height,b.block_hash blk_hash,b.timestamp,COALESCE(m.\"methodName\",m.bytecode,substring(ae.data::text from 3 for 8),'') as method_name FROM block_action_partition a left join block b on b.block_height=a.block_height left join block_receipts r on r.action_hash=a.action_hash left join action_execution ae on ae.action_hash=a.action_hash left join method_bytes m on substring(ae.data::text from 3 for 8)=m.bytecode where a.action_hash=?"
	rows, err := db.Raw(query, actHash).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, common.ErrActionNotExist
	}
	actionInfo := &ActionInfo{}
	if err := db.ScanRows(rows, actionInfo); err != nil {
		return nil, err
	}
	return actionInfo, nil
}

func GetActionInfoByBlockHeightAndContractAddress(blockHeight uint64, contractAddress string) (*ActionInfo, error) {
	var actionInfo *ActionInfo
	db := db.DB()

	query := "SELECT a.action_hash act_hash,a.action_type act_type,a.sender,a.recipient,a.amount,a.gas_price*r.gas_consumed as gas_fee,a.block_height blk_height,b.block_hash blk_hash,b.timestamp FROM block_action_partition a left join block b on b.block_height=a.block_height left join block_receipts r on r.action_hash=a.action_hash where a.block_height=? and (a.contract_address=? or a.recipient=?)"
	if err := db.Raw(query, blockHeight, contractAddress, contractAddress).Scan(&actionInfo).Error; err != nil {
		return nil, err
	}
	if actionInfo == nil {
		return nil, common.ErrActionNotExist
	}
	return actionInfo, nil
}

func GetBlockReceiptTransactionByHash(actHash string) ([]*BlockReceiptTransaction, error) {
	var blkReceiptTransactions []*BlockReceiptTransaction
	db := db.DB()

	query := "SELECT * FROM block_receipt_transactions WHERE action_hash=?"
	if err := db.Raw(query, actHash).Scan(&blkReceiptTransactions).Error; err != nil {
		return nil, err
	}
	return blkReceiptTransactions, nil
}

func GetActionCountByType(ctx context.Context, typ string) (int64, error) {
	var count int64
	db := db.DB()
	//TODO: fix the slow query to get the count
	if err := db.Table("block_action_partition a").WithContext(ctx).Where("a.action_type=?", typ).Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func GetActionCount() (int64, error) {
	var count int64
	db := db.DB()
	// On Postgres, summing pg_class.reltuples across the partition children returns in <1ms
	// vs ~5s for COUNT(*) on the 300M+ row block_action_partition. Drift is bounded by
	// autovacuum cadence (typically <1%), acceptable for the /txs page total counter.
	if db.Dialector.Name() == "postgres" {
		err := db.Raw(`SELECT COALESCE(sum(c.reltuples), 0)::bigint
			FROM pg_inherits i
			JOIN pg_class c ON c.oid = i.inhrelid
			WHERE i.inhparent = 'block_action_partition'::regclass`).Scan(&count).Error
		if err == nil {
			return count, nil
		}
		// Fall back to the exact count on error (e.g. partition parent missing in tests).
	}
	if err := db.Table("block_action_partition").Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func GetActionCountFromHeight(startBh uint64) (int64, error) {
	var count int64
	db := db.DB()
	if err := db.Table("block_action_partition").Where("block_height >= ?", startBh).Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func GetActionInfoListFromHeight(startBh uint64, skip, first uint64) ([]*ActionInfo, error) {
	var actionInfos []*ActionInfo
	db := db.DB()
	query := `SELECT b.act_hash,b.act_type,b.sender,b.recipient,b.amount,b.gas_price*r.gas_consumed as gas_fee,b.gas_price,b.gas_limit gas_limit,r.gas_consumed gas_consumed,b.nonce,r.status,b.contract_address,b.blk_height,blk.block_hash blk_hash,blk.timestamp,COALESCE(m."methodName",m.bytecode,substring(ae.data::text from 3 for 8),'') as method_name FROM (SELECT a.id,a.action_hash act_hash,a.action_type act_type,a.sender,a.recipient,a.amount,a.gas_price,a.gas_limit,a.nonce,a.contract_address,a.block_height blk_height FROM block_action_partition a WHERE a.block_height >= ? ORDER BY a.id DESC LIMIT ? OFFSET ?) b LEFT JOIN block blk ON blk.block_height=b.blk_height LEFT JOIN block_receipts r ON r.action_hash=b.act_hash LEFT JOIN action_execution ae ON ae.action_hash=b.act_hash LEFT JOIN method_bytes m ON substring(ae.data::text from 3 for 8)=m.bytecode ORDER BY b.id DESC`
	if err := db.Raw(query, startBh, first, skip).Scan(&actionInfos).Error; err != nil {
		return nil, err
	}
	return actionInfos, nil
}

func GetActionCountByHeight(height uint64) (int64, error) {
	var count int64
	db := db.DB()
	if err := db.Table("block_action_partition").Where("block_height=?", height).Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func GetActionInfoByHeight(height uint64, skip, first uint64) ([]*ActionInfo, error) {
	var actionInfos []*ActionInfo
	db := db.DB()
	query := `SELECT b.act_hash,b.act_type,b.sender,b.recipient,b.amount,b.gas_price*r.gas_consumed as gas_fee,b.gas_price,b.gas_limit gas_limit,r.gas_consumed gas_consumed,b.nonce,r.status,b.contract_address,b.blk_height,blk.block_hash blk_hash,blk.timestamp,COALESCE(m."methodName",m.bytecode,substring(ae.data::text from 3 for 8),'') as method_name FROM (SELECT a.id,a.action_hash act_hash,a.action_type act_type,a.sender,a.recipient,a.amount,a.gas_price,a.gas_limit,a.nonce,a.contract_address,a.block_height blk_height FROM block_action_partition a WHERE a.block_height=? ORDER BY a.id DESC LIMIT ? OFFSET ?) b LEFT JOIN block blk ON blk.block_height=b.blk_height LEFT JOIN block_receipts r ON r.action_hash=b.act_hash LEFT JOIN action_execution ae ON ae.action_hash=b.act_hash LEFT JOIN method_bytes m ON substring(ae.data::text from 3 for 8)=m.bytecode ORDER BY b.id DESC`
	if err := db.Raw(query, height, first, skip).Scan(&actionInfos).Error; err != nil {
		return nil, err
	}
	return actionInfos, nil
}

func GetActionInfoList(skip, first uint64) ([]*ActionInfo, error) {
	var actionInfos []*ActionInfo
	db := db.DB()
	query := `SELECT b.act_hash,b.act_type,b.sender,b.recipient,b.amount,b.gas_price*r.gas_consumed as gas_fee,b.gas_price,b.gas_limit gas_limit,r.gas_consumed gas_consumed,b.nonce,r.status,b.contract_address,b.blk_height,blk.block_hash blk_hash,blk.timestamp,COALESCE(m."methodName",m.bytecode,substring(ae.data::text from 3 for 8),'') as method_name FROM (SELECT a.id,a.action_hash act_hash,a.action_type act_type,a.sender,a.recipient,a.amount,a.gas_price,a.gas_limit,a.nonce,a.contract_address,a.block_height blk_height FROM block_action_partition a WHERE a.id IN (SELECT id FROM block_action_partition ORDER BY id DESC LIMIT ? OFFSET ?) ) b LEFT JOIN block blk ON blk.block_height=b.blk_height LEFT JOIN block_receipts r ON r.action_hash=b.act_hash LEFT JOIN action_execution ae ON ae.action_hash=b.act_hash LEFT JOIN method_bytes m ON substring(ae.data::text from 3 for 8)=m.bytecode ORDER BY b.id DESC`
	if err := db.Raw(query, first, skip).Scan(&actionInfos).Error; err != nil {
		return nil, err
	}
	return actionInfos, nil
}

func GetActionInfoByType(ctx context.Context, typ string, skip, first uint64) ([]*ActionInfo, error) {
	var actionInfos []*ActionInfo
	db := db.DB()
	query := "SELECT a.action_hash act_hash,a.action_type act_type,a.sender,a.recipient,a.amount,a.gas_price*r.gas_consumed as gas_fee,a.block_height blk_height,b.block_hash blk_hash,b.timestamp FROM (SELECT a.action_hash,a.action_type,a.sender,a.recipient,a.amount,a.block_height,a.gas_price FROM block_action_partition a where a.action_type=? order by id desc limit ? offset ?) a left join block b on b.block_height=a.block_height left join block_receipts r on r.action_hash=a.action_hash"
	if err := db.WithContext(ctx).Raw(query, typ, first, skip).Scan(&actionInfos).Error; err != nil {
		return nil, err
	}
	return actionInfos, nil
}

func GetContractInteractors(address string, startTime string) ([]string, error) {
	var senders []string
	db := db.DB()
	var query string
	var args []interface{}
	if startTime != "" {
		query = `SELECT DISTINCT a.sender FROM block_action_partition a WHERE a.contract_address=? AND a.action_type='execution' AND a.timestamp >= ?::timestamp UNION SELECT DISTINCT a.sender FROM block_action_partition a WHERE a.recipient=? AND a.action_type='execution' AND a.timestamp >= ?::timestamp`
		args = []interface{}{address, startTime, address, startTime}
	} else {
		query = `SELECT DISTINCT a.sender FROM block_action_partition a WHERE a.contract_address=? AND a.action_type='execution' UNION SELECT DISTINCT a.sender FROM block_action_partition a WHERE a.recipient=? AND a.action_type='execution'`
		args = []interface{}{address, address}
	}
	if err := db.Raw(query, args...).Scan(&senders).Error; err != nil {
		return nil, err
	}
	return senders, nil
}
