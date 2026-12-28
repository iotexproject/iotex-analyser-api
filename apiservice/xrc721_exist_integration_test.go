package apiservice

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/iotexproject/iotex-analyser-api/api"
	"github.com/iotexproject/iotex-analyser-api/common/actions"
	"github.com/iotexproject/iotex-analyser-api/config"
	"github.com/iotexproject/iotex-analyser-api/db"
	"github.com/stretchr/testify/require"
)

// setupScratchPG creates a throwaway database on the ITEST_DB_* server, points db.DB() at
// it and drops it afterwards, so the test can create tables without touching real data.
// ITEST_DB_* must allow CREATE DATABASE (it skips otherwise).
func setupScratchPG(t *testing.T) {
	t.Helper()
	setupRealPG(t)
	admin := db.DB()
	name := fmt.Sprintf("itest_scratch_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE DATABASE " + name).Error; err != nil {
		t.Skipf("cannot create scratch database: %v", err)
	}
	saved := config.Default.Database.Name
	// Registered before connecting, so a failed connect still drops the database and puts
	// the configuration and the package-level handle back.
	t.Cleanup(func() {
		if cur := db.DB(); cur != nil && cur != admin {
			if sqlDB, err := cur.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
		db.Replace(admin)
		config.Default.Database.Name = saved
		if err := admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error; err != nil {
			t.Errorf("drop scratch database %s: %v", name, err)
		}
	})
	config.Default.Database.Name = name
	_, err := db.Connect() // also replaces the package-level handle
	require.NoError(t, err)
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
		action_hash text, contract_address text, token_id numeric(128,0), sender text, recipient text, "timestamp" timestamp)
		WITH (autovacuum_enabled = false)`).Error)

	// Never analyzed and empty: reltuples is -1 on PostgreSQL 14+, which must not become a
	// huge uint64.
	resp, err := svc.XRC721ByPage(ctx, &api.XRC721ByPageRequest{})
	require.NoError(t, err)
	require.False(t, resp.Exist)
	require.Zero(t, resp.Count)

	require.NoError(t, db.DB().Exec(`INSERT INTO erc721_transfers_v2_2_3
		SELECT i, 100 + i, 'h' || i, '`+nftAddrC1+`', i, '`+nftHolderA+`', '`+nftHolderB+`', '2021-04-17 09:23:05'
		FROM generate_series(1, 50) i`).Error)
	check := func(label string) {
		t.Helper()
		resp, err := svc.XRC721ByPage(ctx, &api.XRC721ByPageRequest{})
		require.NoError(t, err)
		require.True(t, resp.Exist, label)
		require.EqualValues(t, 50, resp.Count, label)
		require.NotEmpty(t, resp.Xrc721, label)
		require.Equal(t, "h50", resp.Xrc721[0].ActHash, "newest first")
	}
	// Rows but no ANALYZE yet: the estimate is still -1, so the exact count is used.
	check("before ANALYZE")
	require.NoError(t, db.DB().Exec(`ANALYZE erc721_transfers_v2_2_3`).Error)
	check("after ANALYZE")

	// The estimate, not an exact count, answers once the table is analyzed: rows added
	// since then are not in it (autovacuum is off for this table). A wrong table name in
	// the estimate query would fall back to the exact count, 60.
	require.NoError(t, db.DB().Exec(`INSERT INTO erc721_transfers_v2_2_3
		SELECT i, 100 + i, 'h' || i, '`+nftAddrC1+`', i, '`+nftHolderA+`', '`+nftHolderB+`', '2021-04-17 09:23:05'
		FROM generate_series(51, 60) i`).Error)
	resp, err = svc.XRC721ByPage(ctx, &api.XRC721ByPageRequest{})
	require.NoError(t, err)
	require.EqualValues(t, 50, resp.Count, "estimate from the last ANALYZE")
	require.Equal(t, "h60", resp.Xrc721[0].ActHash)

	// A same-named table in another schema must not change the estimate.
	require.NoError(t, db.DB().Exec(`CREATE SCHEMA other`).Error)
	require.NoError(t, db.DB().Exec(`CREATE TABLE other.erc721_transfers_v2_2_3 AS SELECT * FROM erc721_transfers_v2_2_3 LIMIT 7`).Error)
	require.NoError(t, db.DB().Exec(`ANALYZE other.erc721_transfers_v2_2_3`).Error)
	resp, err = svc.XRC721ByPage(ctx, &api.XRC721ByPageRequest{})
	require.NoError(t, err)
	require.EqualValues(t, 50, resp.Count, "only public.erc721_transfers_v2_2_3 is estimated")

	resp2, err := svc.XRC721ByAddress(ctx, &api.XRC721ByAddressRequest{Address: nftHolderB})
	require.NoError(t, err)
	require.EqualValues(t, 60, resp2.Count)
	resp3, err := svc.XRC721ByContractAddress(ctx, &api.XRC721ByContractAddressRequest{Address: nftAddrC1})
	require.NoError(t, err)
	require.EqualValues(t, 60, resp3.Count)
}

func TestXRC721Counts_Integration_Capped(t *testing.T) {
	setupScratchPG(t)
	svc := &XRC721Service{}
	ctx := context.Background()
	require.NoError(t, db.DB().Exec(`CREATE TABLE erc721_transfers_v2_2_3 (id bigint PRIMARY KEY, block_height bigint,
		action_hash text, contract_address text, token_id numeric(128,0), sender text, recipient text, "timestamp" timestamp)
		WITH (autovacuum_enabled = false)`).Error)
	require.NoError(t, db.DB().Exec(`INSERT INTO erc721_transfers_v2_2_3
		SELECT i, i, 'h' || i, '`+nftAddrC1+`', i, '`+nftHolderA+`', '`+nftHolderB+`', '2021-04-17 09:23:05'
		FROM generate_series(1, ?::bigint) i`, actions.Xrc721CountCap+1).Error)

	byAddr, err := svc.XRC721ByAddress(ctx, &api.XRC721ByAddressRequest{Address: nftHolderB})
	require.NoError(t, err)
	require.EqualValues(t, actions.Xrc721CountCap, byAddr.Count)
	require.Equal(t, fmt.Sprintf("h%d", actions.Xrc721CountCap+1), byAddr.Xrc721[0].ActHash, "the page is not capped")

	byContract, err := svc.XRC721ByContractAddress(ctx, &api.XRC721ByContractAddressRequest{Address: nftAddrC1})
	require.NoError(t, err)
	require.EqualValues(t, actions.Xrc721CountCap, byContract.Count)

	// Not analyzed, so XRC721ByPage takes the exact-count fallback, which is capped too.
	byPage, err := svc.XRC721ByPage(ctx, &api.XRC721ByPageRequest{})
	require.NoError(t, err)
	require.EqualValues(t, actions.Xrc721CountCap, byPage.Count)
}
