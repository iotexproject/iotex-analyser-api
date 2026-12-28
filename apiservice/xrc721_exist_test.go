package apiservice

import (
	"context"
	"testing"

	"github.com/iotexproject/iotex-analyser-api/api"
	"github.com/iotexproject/iotex-analyser-api/api/pagination"
	"github.com/iotexproject/iotex-analyser-api/db"
	"github.com/stretchr/testify/require"
)

const (
	nftHolderA = "io1net7798wxhj8667gg67wvfpquq2xg44gxgcqv2"
	nftHolderB = "io18klsywn05cncek6892uuuq0hhyacqrsh0ep575"
	nftNobody  = "io1tax67ghfu3629hyh8z3zsyaf8ams7u5l6u25cm"
	nftAddrC1  = "io104z744srvrvxdtk0kzp7hkquqyxkvyt9uqz6u7"
	nftAddrC2  = "io1w04fnmnrsxju6czxhy5y494lgk64l7cad6dgf2"
)

// useFreshSQLite is useSQLite plus closing the pool afterwards. The shared-cache in-memory
// database lives as long as a connection does, so without the close a second run
// (go test -count=2) finds the tables already there.
func useFreshSQLite(t *testing.T) {
	t.Helper()
	useSQLite(t)
	g := db.DB()
	t.Cleanup(func() {
		if sqlDB, err := g.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
}

// seedErc721V2 creates only the table the erc721_v2 indexer plugin writes. The legacy
// erc721_transfers table is deliberately absent, as it is on the production database.
func seedErc721V2(t *testing.T) {
	t.Helper()
	useFreshSQLite(t)
	require.NoError(t, db.DB().Exec(`CREATE TABLE erc721_transfers_v2_2_3 (
		id INTEGER PRIMARY KEY, block_height INTEGER, action_hash TEXT, contract_address TEXT,
		token_id TEXT, sender TEXT, recipient TEXT, timestamp DATETIME)`).Error)
	rows := []struct {
		id              int
		hash, ca, token string
		from, to        string
	}{
		{1, "h1", nftAddrC1, "1", "io1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqd39ym7", nftHolderA},
		{2, "h2", nftAddrC1, "1", nftHolderA, nftHolderB},
		{3, "h3", nftAddrC2, "7", nftHolderB, nftHolderA},
		{4, "h4", nftAddrC2, "8", nftHolderA, nftHolderA}, // self transfer
		{5, "h5", nftAddrC1, "2", nftHolderB, nftHolderB},
	}
	for _, r := range rows {
		require.NoError(t, db.DB().Exec(`INSERT INTO erc721_transfers_v2_2_3 VALUES (?,?,?,?,?,?,?,'2021-04-17 09:23:05')`,
			r.id, 100+r.id, r.hash, r.ca, r.token, r.from, r.to).Error)
	}
}

func actHashes721(xs []*api.Xrc721Action) []string {
	out := make([]string, 0, len(xs))
	for _, x := range xs {
		out = append(out, x.ActHash)
	}
	return out
}

func TestXRC721ByAddress_ReadsV2Table(t *testing.T) {
	seedErc721V2(t)
	svc := &XRC721Service{}
	ctx := context.Background()

	resp, err := svc.XRC721ByAddress(ctx, &api.XRC721ByAddressRequest{Address: nftHolderA})
	require.NoError(t, err)
	require.True(t, resp.Exist)
	require.EqualValues(t, 4, resp.Count, "a self transfer counts once")
	require.Equal(t, []string{"h4", "h3", "h2", "h1"}, actHashes721(resp.Xrc721), "newest first")
	require.Equal(t, nftAddrC2, resp.Xrc721[0].Contract)
	require.Equal(t, "8", resp.Xrc721[0].Amount, "token id is returned as amount")

	resp, err = svc.XRC721ByAddress(ctx, &api.XRC721ByAddressRequest{
		Address: nftHolderA, Pagination: &pagination.Pagination{Skip: 1, First: 2}})
	require.NoError(t, err)
	require.EqualValues(t, 4, resp.Count)
	require.Equal(t, []string{"h3", "h2"}, actHashes721(resp.Xrc721))

	resp, err = svc.XRC721ByAddress(ctx, &api.XRC721ByAddressRequest{Address: nftNobody})
	require.NoError(t, err)
	require.False(t, resp.Exist)
	require.Zero(t, resp.Count)
	require.Empty(t, resp.Xrc721)
}

func TestXRC721ByContractAddress_ReadsV2Table(t *testing.T) {
	seedErc721V2(t)
	svc := &XRC721Service{}
	resp, err := svc.XRC721ByContractAddress(context.Background(), &api.XRC721ByContractAddressRequest{Address: nftAddrC1})
	require.NoError(t, err)
	require.True(t, resp.Exist)
	require.EqualValues(t, 3, resp.Count)
	require.Equal(t, []string{"h5", "h2", "h1"}, actHashes721(resp.Xrc721))
}

func TestActionByType_SetsExist(t *testing.T) {
	useFreshSQLite(t)
	for _, ddl := range []string{
		`CREATE TABLE block_action_partition (id INTEGER PRIMARY KEY, action_hash TEXT, action_type TEXT,
			sender TEXT, recipient TEXT, amount TEXT, block_height INTEGER, gas_price TEXT)`,
		`CREATE TABLE block (block_height INTEGER PRIMARY KEY, block_hash TEXT, timestamp DATETIME)`,
		`CREATE TABLE block_receipts (action_hash TEXT, gas_consumed INTEGER)`,
		`INSERT INTO block_action_partition VALUES (1,'a1','transfer','s','r','1',10,'1')`,
		`INSERT INTO block VALUES (10,'b10','2021-04-17 09:23:05')`,
	} {
		require.NoError(t, db.DB().Exec(ddl).Error)
	}
	svc := &ActionService{}
	resp, err := svc.ActionByType(context.Background(), &api.ActionByTypeRequest{Type: "transfer"})
	require.NoError(t, err)
	require.EqualValues(t, 1, resp.Count)
	require.Len(t, resp.Actions, 1)
	require.True(t, resp.Exist, "rows were returned, so exist must be true")

	resp, err = svc.ActionByType(context.Background(), &api.ActionByTypeRequest{Type: "nothing"})
	require.NoError(t, err)
	require.False(t, resp.Exist)
	require.Zero(t, resp.Count)
}
