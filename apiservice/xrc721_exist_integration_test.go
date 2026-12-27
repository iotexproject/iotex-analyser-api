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
		action_hash text, contract_address text, token_id numeric(128,0), sender text, recipient text, "timestamp" timestamp)`).Error)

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

	resp2, err := svc.XRC721ByAddress(ctx, &api.XRC721ByAddressRequest{Address: nftHolderB})
	require.NoError(t, err)
	require.EqualValues(t, 50, resp2.Count)
	resp3, err := svc.XRC721ByContractAddress(ctx, &api.XRC721ByContractAddressRequest{Address: nftAddrC1})
	require.NoError(t, err)
	require.EqualValues(t, 50, resp3.Count)
}
