package apiservice

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/iotexproject/iotex-analyser-api/api"
	"github.com/iotexproject/iotex-analyser-api/config"
	"github.com/iotexproject/iotex-analyser-api/db"
	"github.com/stretchr/testify/require"
)

// setupScratchPG creates a throwaway database on the ITEST_DB_* server, points db.DB() at
// it and drops it afterwards, so the test can create tables without touching real data.
func setupScratchPG(t *testing.T) {
	t.Helper()
	setupRealPG(t)
	admin := db.DB()
	name := fmt.Sprintf("itest_scratch_%d", time.Now().UnixNano())
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	saved := config.Default.Database.Name
	config.Default.Database.Name = name
	scratch, err := db.Connect()
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := scratch.DB(); err == nil {
			_ = sqlDB.Close()
		}
		config.Default.Database.Name = saved
		_, _ = db.Connect()
		require.NoError(t, db.DB().Exec("DROP DATABASE IF EXISTS "+name).Error)
	})
}

func TestActionByAddress_Integration_SetsExist(t *testing.T) {
	setupScratchPG(t)
	for _, ddl := range []string{
		`CREATE TABLE block_action_partition (id bigint PRIMARY KEY, action_hash text, action_type text,
			sender text, recipient text, amount text, block_height bigint, gas_price numeric, nonce bigint,
			contract_address text)`,
		`CREATE TABLE block (block_height bigint PRIMARY KEY, block_hash text, "timestamp" timestamp)`,
		`CREATE TABLE block_receipts (action_hash text, gas_consumed bigint, status bigint)`,
		`CREATE TABLE action_execution (action_hash text, data bytea)`,
		`CREATE TABLE method_bytes ("methodName" text, bytecode text)`,
		`INSERT INTO block VALUES (10, 'b10', '2021-04-17 09:23:05')`,
		`INSERT INTO block_action_partition VALUES (1, 'a1', 'transfer', '` + nftHolderA + `', '` + nftHolderB + `', '1', 10, 1, 0, '')`,
	} {
		require.NoError(t, db.DB().Exec(ddl).Error)
	}
	svc := &ActionService{}
	ctx := context.Background()

	resp, err := svc.ActionByAddress(ctx, &api.ActionByAddressRequest{Address: nftHolderA})
	require.NoError(t, err)
	require.EqualValues(t, 1, resp.Count)
	require.Len(t, resp.Actions, 1)
	require.True(t, resp.Exist, "rows were returned, so exist must be true")

	resp, err = svc.ActionByAddress(ctx, &api.ActionByAddressRequest{Address: nftNobody})
	require.NoError(t, err)
	require.False(t, resp.Exist)
	require.Zero(t, resp.Count)
	require.Empty(t, resp.Actions)
}

func TestXRC721ByPage_Integration_ReadsV2Table(t *testing.T) {
	setupScratchPG(t)
	svc := &XRC721Service{}
	ctx := context.Background()
	require.NoError(t, db.DB().Exec(`CREATE TABLE erc721_transfers_v2_2_3 (id bigint PRIMARY KEY, block_height bigint,
		action_hash text, contract_address text, token_id numeric(128,0), sender text, recipient text, "timestamp" timestamp)`).Error)

	// Never analyzed: reltuples is -1 on PostgreSQL 14+, which must not become a huge uint64.
	resp, err := svc.XRC721ByPage(ctx, &api.XRC721ByPageRequest{})
	require.NoError(t, err)
	require.False(t, resp.Exist)
	require.Zero(t, resp.Count)

	require.NoError(t, db.DB().Exec(`INSERT INTO erc721_transfers_v2_2_3
		SELECT i, 100 + i, 'h' || i, '`+nftAddrC1+`', i, '`+nftHolderA+`', '`+nftHolderB+`', '2021-04-17 09:23:05'
		FROM generate_series(1, 50) i`).Error)
	require.NoError(t, db.DB().Exec(`ANALYZE erc721_transfers_v2_2_3`).Error)

	resp, err = svc.XRC721ByPage(ctx, &api.XRC721ByPageRequest{})
	require.NoError(t, err)
	require.True(t, resp.Exist)
	require.EqualValues(t, 50, resp.Count)
	require.NotEmpty(t, resp.Xrc721)
	require.Equal(t, "h50", resp.Xrc721[0].ActHash, "newest first")

	resp2, err := svc.XRC721ByAddress(ctx, &api.XRC721ByAddressRequest{Address: nftHolderB})
	require.NoError(t, err)
	require.EqualValues(t, 50, resp2.Count)
	resp3, err := svc.XRC721ByContractAddress(ctx, &api.XRC721ByContractAddressRequest{Address: nftAddrC1})
	require.NoError(t, err)
	require.EqualValues(t, 50, resp3.Count)
}
