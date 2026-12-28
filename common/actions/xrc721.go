package actions

import (
	"context"

	"github.com/iotexproject/iotex-analyser-api/db"
)

// Xrc721CountCap bounds the exact transfer counts. The busiest contract has over 20M
// transfers on mainnet and counting them all takes seconds on every request; past the cap
// the count is reported as Xrc721CountCap, as GetNFTTransferList does.
const Xrc721CountCap = 1000000

const xrc721Columns = "t1.action_hash,t1.sender,t1.recipient,t1.token_id amount,t1.block_height,t1.timestamp,t1.contract_address"

func GetXrc721CountByAddress(ctx context.Context, address string) (int64, error) {
	var count int64
	query := "select count(*) from (select 1 from erc721_transfers_v2_2_3 where sender=? or recipient=? limit ?) t"
	if err := db.DB().WithContext(ctx).Raw(query, address, address, Xrc721CountCap).Scan(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func GetXrc721InfoByAddress(ctx context.Context, address string, skip, first uint64) ([]*XrcInfo, error) {
	var lists []*XrcInfo
	query := "select " + xrc721Columns + " from erc721_transfers_v2_2_3 t1 where (sender=? or recipient=?) order by t1.id desc limit ? offset ?"
	if err := db.DB().WithContext(ctx).Raw(query, address, address, first, skip).Scan(&lists).Error; err != nil {
		return nil, err
	}
	return lists, nil
}

func GetXrc721CountByContractAddress(ctx context.Context, address string) (int64, error) {
	var count int64
	query := "select count(*) from (select 1 from erc721_transfers_v2_2_3 where contract_address=? limit ?) t"
	if err := db.DB().WithContext(ctx).Raw(query, address, Xrc721CountCap).Scan(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func GetXrc721InfoByContractAddress(ctx context.Context, address string, skip, first uint64) ([]*XrcInfo, error) {
	var lists []*XrcInfo
	query := "select " + xrc721Columns + " from erc721_transfers_v2_2_3 t1 where contract_address=? order by t1.id desc limit ? offset ?"
	if err := db.DB().WithContext(ctx).Raw(query, address, first, skip).Scan(&lists).Error; err != nil {
		return nil, err
	}
	return lists, nil
}

// GetXrc721Count returns the planner's row estimate for the transfer table. reltuples is
// -1 (0 before PostgreSQL 14) until the table is first analyzed; then it falls back to an
// exact count, capped like the others, rather than report an empty table that has rows.
// The table is looked up by its schema-qualified name, so a same-named table in another
// schema cannot add a second row.
func GetXrc721Count(ctx context.Context) (int64, error) {
	var count int64
	gdb := db.DB().WithContext(ctx)
	query := "select greatest(reltuples, 0)::bigint from pg_class where oid = to_regclass('public.erc721_transfers_v2_2_3')"
	if err := gdb.Raw(query).Scan(&count).Error; err != nil {
		return 0, err
	}
	if count > 0 {
		return count, nil
	}
	query = "select count(*) from (select 1 from erc721_transfers_v2_2_3 limit ?) t"
	if err := gdb.Raw(query, Xrc721CountCap).Scan(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func GetXrc721InfoByPage(ctx context.Context, skip, first uint64) ([]*XrcInfo, error) {
	var lists []*XrcInfo
	query := "select " + xrc721Columns + " from erc721_transfers_v2_2_3 t1 order by t1.id desc limit ? offset ?"
	if err := db.DB().WithContext(ctx).Raw(query, first, skip).Scan(&lists).Error; err != nil {
		return nil, err
	}
	return lists, nil
}

func GetXrc721ContractAddressCount() (int64, error) {
	var count int64
	db := db.DB()
	query := "SELECT COUNT(DISTINCT contract_address) FROM erc721_holders"
	if err := db.Raw(query).Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func GetXrc721ContractAddress(skip, first uint64) ([]string, error) {
	var lists []string
	db := db.DB()
	query := "SELECT DISTINCT contract_address FROM erc721_holders limit ? offset ?"
	if err := db.Raw(query, first, skip).Scan(&lists).Error; err != nil {
		return nil, err
	}
	return lists, nil
}

func GetXrc721TokenHolderCountByTokenAddress(contractAddress string) (int64, error) {
	var count int64
	db := db.DB()
	query := "SELECT COUNT(1) FROM erc721_holders WHERE contract_address=?"
	if err := db.Raw(query, contractAddress).Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func GetXrc721TokenHolder(contractAddress string, skip, first uint64) ([]string, error) {
	var lists []string
	db := db.DB()
	query := "SELECT holder FROM erc721_holders WHERE contract_address=? limit ? offset ?"
	if err := db.Raw(query, contractAddress, first, skip).Scan(&lists).Error; err != nil {
		return nil, err
	}
	return lists, nil
}
