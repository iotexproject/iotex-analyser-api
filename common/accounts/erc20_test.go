package accounts

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// stubAPI answers ReadContract locally, so the test needs no chain endpoint.
type stubAPI struct {
	iotexapi.APIServiceClient
	data string
	err  error
	req  *iotexapi.ReadContractRequest
}

func (s *stubAPI) ReadContract(_ context.Context, in *iotexapi.ReadContractRequest, _ ...grpc.CallOption) (*iotexapi.ReadContractResponse, error) {
	s.req = in
	if s.err != nil {
		return nil, s.err
	}
	return &iotexapi.ReadContractResponse{Data: s.data}, nil
}

func TestReadERC20Decimals(t *testing.T) {
	const contract = "io1f4acssp65t6s90egjkzpvrdsrjjyysnvxgqjrh"

	t.Run("reads decimals()", func(t *testing.T) {
		api := &stubAPI{data: strings.Repeat("0", 62) + "12"} // uint256 18
		decimals, err := ReadERC20Decimals(api, contract)
		require.NoError(t, err)
		require.Equal(t, 18, decimals)
		require.Equal(t, contract, api.req.GetExecution().GetContract())
		require.Equal(t, []byte{0x31, 0x3c, 0xe5, 0x67}, api.req.GetExecution().GetData(), "decimals() selector")
	})
	t.Run("RPC error falls back to 6", func(t *testing.T) {
		decimals, err := ReadERC20Decimals(&stubAPI{err: errors.New("unavailable")}, contract)
		require.NoError(t, err)
		require.Equal(t, 6, decimals)
	})
	t.Run("empty result falls back to 6", func(t *testing.T) {
		decimals, err := ReadERC20Decimals(&stubAPI{}, contract)
		require.NoError(t, err)
		require.Equal(t, 6, decimals)
	})
}
