package auth

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-analyser-api/config"
)

func TestWhitelistComesFromConfig(t *testing.T) {
	iss := newTestIssuer(t)
	saved := config.Default
	t.Cleanup(func() { config.Default = saved })

	config.Default.RateLimit.Whitelist = nil
	l, err := LimitsFromConfig()
	require.NoError(t, err)
	require.Nil(t, l.Whitelist)
	n, configured := NewLimiter(l).WhitelistSize()
	require.False(t, configured)
	require.Equal(t, len(whitelistID), n)

	config.Default.RateLimit.Whitelist = []string{strings.ToUpper(iss.addr[:3]) + iss.addr[3:]}
	l, err = LimitsFromConfig()
	require.NoError(t, err)
	require.Equal(t, []string{strings.ToLower(iss.addr)}, l.Whitelist)
	n, configured = NewLimiter(l).WhitelistSize()
	require.True(t, configured)
	require.Equal(t, 1, n)

	config.Default.RateLimit.Whitelist = []string{"nope"}
	_, err = LimitsFromConfig()
	require.Error(t, err)
}

// A configured whitelist exempts its issuers on REST, GraphQL and the
// unauthenticated endpoints, and replaces the built-in list: an issuer that is
// only on the built-in list is limited like any other.
func TestConfiguredWhitelistReplacesBuiltIn(t *testing.T) {
	listed, builtIn := newTestIssuer(t), newTestIssuer(t)
	orig := whitelistID
	whitelistID = append(append([]string{}, orig...), builtIn.addr)
	defer func() { whitelistID = orig }()

	l := NewLimiter(Limits{IssuerPerMinute: 2, IPEnabled: true, IPPerMinute: 2, MaxConcurrent: 1, Whitelist: []string{strings.ToUpper(listed.addr)}})
	l.sem <- struct{}{} // concurrency cap exhausted
	be := &backend{}
	rest := NewRESTMiddleware(l)(be)
	gql := NewGraphQLMiddleware(l, playground())(be)

	for i := 0; i < 10; i++ {
		require.Equal(t, http.StatusOK, do(rest, "POST", restPath, bearer(listed.token(t)), nil).Code, "listed REST %d", i)
		require.Equal(t, http.StatusOK, do(gql, "POST", graphqlPath, bearer(listed.token(t)), nil).Code, "listed GraphQL %d", i)
		require.Equal(t, http.StatusOK, do(rest, "POST", unauthPath, bearer(listed.token(t)), nil).Code, "listed unauthenticated %d", i)
	}
	require.Equal(t, http.StatusServiceUnavailable, do(rest, "POST", restPath, bearer(builtIn.token(t)), nil).Code, "built-in list ignored once a whitelist is configured")
	require.Equal(t, 30, be.hits)
}

// Without a configured whitelist the built-in list still applies.
func TestBuiltInWhitelistWhenUnconfigured(t *testing.T) {
	builtIn := newTestIssuer(t)
	orig := whitelistID
	whitelistID = append(append([]string{}, orig...), builtIn.addr)
	defer func() { whitelistID = orig }()

	l := NewLimiter(Limits{IssuerPerMinute: 1, MaxConcurrent: 1})
	l.sem <- struct{}{}
	be := &backend{}
	for i := 0; i < 5; i++ {
		require.Equal(t, http.StatusOK, do(NewRESTMiddleware(l)(be), "POST", restPath, bearer(builtIn.token(t)), nil).Code, "request %d", i)
	}
}
