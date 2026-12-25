package apiservice

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/iotexproject/iotex-analyser-api/api"
	"github.com/iotexproject/iotex-analyser-api/common"
	"github.com/iotexproject/iotex-analyser-api/db"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	graphqlruntime "github.com/ysugimoto/grpc-graphql-gateway/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const actionNotFoundMessage = "action not found"

// A missing action is NotFound, however many layers wrap it; the message is
// fixed. Every other failure is passed on untouched so the sanitizer still
// reports it as an internal error / timeout / cancellation.
func TestActionByHashError(t *testing.T) {
	for name, err := range map[string]error{
		"plain":       common.ErrActionNotExist,
		"pkg wrapped": errors.Wrap(common.ErrActionNotExist, "lookup 0xdeadbeef"),
		"fmt wrapped": fmt.Errorf("lookup: %w", common.ErrActionNotExist),
	} {
		t.Run(name, func(t *testing.T) {
			got := actionByHashError(err)
			require.Equal(t, codes.NotFound, status.Code(got))
			require.Equal(t, actionNotFoundMessage, status.Convert(got).Message())
			// The NotFound status must survive the sanitizer unchanged.
			require.Equal(t, got, sanitizeError("/m", got))
		})
	}

	dbErr := errors.New(`pq: relation "block_action_partition" does not exist`)
	for name, in := range map[string]error{
		"database":    dbErr,
		"wrapped db":  errors.Wrap(dbErr, "query"),
		"canceled":    context.Canceled,
		"deadline":    context.DeadlineExceeded,
		"other error": errors.New("action does not exist in the replica"), // same text, different error
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, in, actionByHashError(in))
		})
	}
	require.NoError(t, actionByHashError(nil))

	// Real failures keep their old classification after sanitizing.
	require.Equal(t, codes.Internal, status.Code(sanitizeError("/m", actionByHashError(dbErr))))
	require.Equal(t, codes.Canceled, status.Code(sanitizeError("/m", actionByHashError(context.Canceled))))
	require.Equal(t, codes.DeadlineExceeded, status.Code(sanitizeError("/m", actionByHashError(context.DeadlineExceeded))))
}

// actionByHashSurfaces serves ActionService over the production gRPC chain and
// returns the three client-facing paths.
type actionByHashSurfaces struct {
	grpc    func(hash string) error
	rest    func(hash string) (int, string)
	graphql func(hash string) string
}

func newActionByHashSurfaces(t *testing.T) actionByHashSurfaces {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer(grpcServerOptions()...)
	api.RegisterActionServiceServer(srv, &ActionService{})
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	conn, err := grpc.Dial(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })

	gw := runtime.NewServeMux(runtime.WithErrorHandler(gatewayErrorHandler))
	require.NoError(t, api.RegisterActionServiceHandlerServer(context.Background(), gw, &ActionService{}))
	gql := graphqlruntime.NewServeMux()
	require.NoError(t, api.RegisterActionServiceGraphqlHandler(gql, conn))

	return actionByHashSurfaces{
		grpc: func(hash string) error {
			_, err := api.NewActionServiceClient(conn).ActionByHash(context.Background(), &api.ActionByHashRequest{ActHash: hash})
			return err
		},
		rest: func(hash string) (int, string) {
			rr := httptest.NewRecorder()
			body := fmt.Sprintf(`{"actHash":%q}`, hash)
			gw.ServeHTTP(rr, httptest.NewRequest("POST", "/api.ActionService.ActionByHash", strings.NewReader(body)))
			return rr.Code, rr.Body.String()
		},
		graphql: func(hash string) string {
			rr := httptest.NewRecorder()
			q := fmt.Sprintf(`{ ActionByHash(actHash: %q) { exist } }`, hash)
			gql.ServeHTTP(rr, httptest.NewRequest("POST", "/graphql", strings.NewReader(q)))
			return rr.Body.String()
		},
	}
}

// A database failure must stay an internal error on every path; it must not be
// mistaken for a missing action. (The tables do not exist in the in-memory
// SQLite database, so the lookup fails with a genuine driver error.)
func TestActionByHash_DatabaseErrorStaysInternal(t *testing.T) {
	useSQLite(t)
	hash := strings.Repeat("ab", 32)
	s := newActionByHashSurfaces(t)

	_, rawErr := (&ActionService{}).ActionByHash(context.Background(), &api.ActionByHashRequest{ActHash: hash})
	require.Error(t, rawErr)
	require.NotEqual(t, codes.NotFound, status.Code(rawErr))

	err := s.grpc(hash)
	require.Equal(t, codes.Internal, status.Code(err))
	require.Equal(t, "internal error", status.Convert(err).Message())
	requireNoLeak(t, err.Error())

	code, body := s.rest(hash)
	require.Equal(t, http.StatusInternalServerError, code)
	require.Contains(t, body, "internal error")
	requireNoLeak(t, body)

	gql := s.graphql(hash)
	require.Contains(t, gql, "internal error")
	require.NotContains(t, gql, actionNotFoundMessage)
	requireNoLeak(t, gql)
}

// Integration test against a Postgres analyser database (ITEST_DB_*), like the
// other *_Integration_* tests; it is skipped without ITEST_DB_HOST.
func TestActionByHash_Integration_NotFoundAndExisting(t *testing.T) {
	setupRealPG(t)
	s := newActionByHashSurfaces(t)

	var existing string
	require.NoError(t, db.DB().Raw(`SELECT action_hash FROM block_action_partition LIMIT 1`).Row().Scan(&existing),
		"the database needs at least one action")
	require.NotEmpty(t, existing)

	// Not found: well-formed hashes that do not exist, and the odd inputs.
	missing := []string{
		strings.Repeat("0", 64),
		strings.Repeat("f", 64),
		"",
		"0x" + strings.Repeat("0", 64),
		"not-hex",
		strings.Repeat("a", 10000),
	}
	for _, h := range missing {
		name := h
		if len(name) > 20 {
			name = name[:20] + "..."
		}
		t.Run(fmt.Sprintf("missing/%q", name), func(t *testing.T) {
			err := s.grpc(h)
			require.Equal(t, codes.NotFound, status.Code(err))
			require.Equal(t, actionNotFoundMessage, status.Convert(err).Message())

			code, body := s.rest(h)
			require.Equal(t, http.StatusNotFound, code)
			require.Contains(t, body, actionNotFoundMessage)
			require.NotContains(t, body, "internal error")

			gql := s.graphql(h)
			require.Contains(t, gql, actionNotFoundMessage)
			require.NotContains(t, gql, "internal error")
			if len(h) > 0 {
				require.NotContains(t, body+gql+err.Error(), h) // the input is never echoed
			}
		})
	}

	// An existing action is unchanged.
	t.Run("existing", func(t *testing.T) {
		require.NoError(t, s.grpc(existing))
		code, body := s.rest(existing)
		require.Equal(t, http.StatusOK, code)
		require.Contains(t, body, existing)
		require.NotContains(t, s.graphql(existing), `"errors"`)
	})
}
