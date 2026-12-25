package apiservice

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/iotexproject/iotex-analyser-api/api"
	"github.com/iotexproject/iotex-analyser-api/db"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The tests below run the real ActionByHash handler (over gRPC, REST and
// GraphQL) and the real gorm stack against a stub database/sql driver, so they
// need no database and run in CI. The stub decides only what the action lookup
// query returns; every other query gets an empty result.

type fakeLookup int

const (
	lookupZeroRows      fakeLookup = iota // query succeeds, no rows
	lookupFirstNextFail                   // query succeeds, reading the first row fails
	lookupQueryFail                       // the query itself fails
	lookupOneRow                          // query succeeds, one row
)

var errFakeRead = errors.New("fake driver: canceling statement due to statement timeout")

const fakeHash = "aa11bb22cc33dd44ee55ff66aa11bb22cc33dd44ee55ff66aa11bb22cc33dd44"

type fakeConnector struct{ mode fakeLookup }

func (c fakeConnector) Connect(context.Context) (driver.Conn, error) { return fakeConn{c.mode}, nil }
func (c fakeConnector) Driver() driver.Driver                         { return fakeDriver{c} }

type fakeDriver struct{ c fakeConnector }

func (d fakeDriver) Open(string) (driver.Conn, error) { return fakeConn{d.c.mode}, nil }

type fakeConn struct{ mode fakeLookup }

func (fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("fake driver: prepare unsupported") }
func (fakeConn) Close() error                        { return nil }
func (fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("fake driver: tx unsupported") }

func (c fakeConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if !strings.Contains(query, "act_hash") { // not the action lookup
		return &fakeRows{}, nil
	}
	cols := []string{"act_hash", "act_type", "sender", "recipient", "amount", "gas_fee", "gas_price", "gas_limit",
		"gas_consumed", "nonce", "status", "contract_address", "execution_revert_msg", "chain_id", "blk_height",
		"blk_hash", "timestamp", "method_name"}
	switch c.mode {
	case lookupQueryFail:
		return nil, errFakeRead
	case lookupFirstNextFail:
		return &fakeRows{cols: cols, nextErr: errFakeRead}, nil
	case lookupOneRow:
		row := []driver.Value{fakeHash, "transfer", "io1sender", "io1recipient", "1", "2", "3", int64(4),
			int64(5), int64(6), int64(1), "", "", int64(1), int64(7), "blkhash", time.Unix(1700000000, 0), ""}
		return &fakeRows{cols: cols, rows: [][]driver.Value{row}}, nil
	}
	return &fakeRows{cols: cols}, nil
}

type fakeRows struct {
	cols    []string
	rows    [][]driver.Value
	nextErr error
	i       int
}

func (r *fakeRows) Columns() []string { return r.cols }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.nextErr != nil {
		return r.nextErr
	}
	if r.i >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.i])
	r.i++
	return nil
}

// useFakeLookup installs a gorm DB on the stub driver and restores the
// previous global connection when the test ends.
func useFakeLookup(t *testing.T, mode fakeLookup) {
	t.Helper()
	sqlDB := sql.OpenDB(fakeConnector{mode})
	g, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		SkipDefaultTransaction: true,
		Logger:                 logger.Discard,
	})
	require.NoError(t, err)
	restore := db.Replace(g)
	t.Cleanup(func() {
		restore()
		sqlDB.Close()
	})
}

func TestActionByHash_StubDriver(t *testing.T) {
	t.Run("zero rows is NotFound", func(t *testing.T) {
		useFakeLookup(t, lookupZeroRows)
		s := newActionByHashSurfaces(t)

		err := s.grpc(fakeHash)
		require.Equal(t, codes.NotFound, status.Code(err))
		require.Equal(t, actionNotFoundMessage, status.Convert(err).Message())

		code, body := s.rest(fakeHash)
		require.Equal(t, http.StatusNotFound, code)
		require.Contains(t, body, actionNotFoundMessage)

		gql := s.graphql(fakeHash)
		require.Contains(t, gql, actionNotFoundMessage)
		require.Contains(t, gql, "NOTFOUND")
		require.NotContains(t, gql, "internal error")
	})

	// A read failure must never be reported as "not found", whether the driver
	// fails the query or only the first row fetch (which gorm's Scan ignores).
	for name, mode := range map[string]fakeLookup{"first row read fails": lookupFirstNextFail, "query fails": lookupQueryFail} {
		t.Run(name+" is Internal", func(t *testing.T) {
			useFakeLookup(t, mode)
			s := newActionByHashSurfaces(t)

			err := s.grpc(fakeHash)
			require.Equal(t, codes.Internal, status.Code(err))
			require.Equal(t, "internal error", status.Convert(err).Message())
			require.NotContains(t, err.Error(), "statement timeout")

			code, body := s.rest(fakeHash)
			require.Equal(t, http.StatusInternalServerError, code)
			require.Contains(t, body, "internal error")
			require.NotContains(t, body, "statement timeout")

			gql := s.graphql(fakeHash)
			require.Contains(t, gql, "internal error")
			require.NotContains(t, gql, actionNotFoundMessage)
			require.NotContains(t, gql, "statement timeout")
		})
	}

	t.Run("one row is found", func(t *testing.T) {
		useFakeLookup(t, lookupOneRow)
		s := newActionByHashSurfaces(t)

		require.NoError(t, s.grpc(fakeHash))

		resp, err := (&ActionService{}).ActionByHash(context.Background(), &api.ActionByHashRequest{ActHash: fakeHash})
		require.NoError(t, err)
		require.True(t, resp.Exist)
		require.Equal(t, fakeHash, resp.ActionInfo.ActHash)
		require.Equal(t, "io1sender", resp.ActionInfo.Sender)
		require.Equal(t, uint64(7), resp.ActionInfo.BlkHeight)
		require.Equal(t, uint64(1700000000), resp.ActionInfo.Timestamp)

		code, body := s.rest(fakeHash)
		require.Equal(t, http.StatusOK, code)
		require.Contains(t, body, fakeHash)
		require.NotContains(t, s.graphql(fakeHash), `"errors"`)
	})
}

// The stub must not leak into other tests: the previous connection is back.
func TestActionByHash_StubDriverRestoresDB(t *testing.T) {
	before := db.DB()
	t.Run("install", func(t *testing.T) { useFakeLookup(t, lookupZeroRows); require.NotSame(t, before, db.DB()) })
	require.Same(t, before, db.DB())
}
