package auth

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-analyser-api/config"
)

func TestIssuerOverridesComeFromConfig(t *testing.T) {
	partner := newTestIssuer(t)
	saved := config.Default
	t.Cleanup(func() { config.Default = saved })

	config.Default.RateLimit.IssuerOverrides = nil
	l, err := LimitsFromConfig()
	require.NoError(t, err)
	require.Empty(t, l.IssuerQuotas, "no issuer has its own quota unless configured")

	config.Default.RateLimit.IssuerOverrides = []string{strings.ToUpper(partner.addr[:3]) + partner.addr[3:] + ":40"}
	l, err = LimitsFromConfig()
	require.NoError(t, err)
	require.Equal(t, map[string]int{strings.ToLower(partner.addr): 40}, l.IssuerQuotas)
	require.False(t, IsWhitelistedIssuer(partner.addr), "an override is a quota, not a full exemption")

	config.Default.RateLimit.IssuerOverrides = []string{"nope"}
	_, err = LimitsFromConfig()
	require.Error(t, err)
}

// The issuer with its own quota gets that quota; everyone else keeps the
// default, on REST and GraphQL alike.
func TestIssuerOverrideQuota(t *testing.T) {
	partner, other := newTestIssuer(t), newTestIssuer(t)
	l := NewLimiter(Limits{IssuerPerMinute: 5, IssuerQuotas: map[string]int{strings.ToUpper(partner.addr): 30}})
	be := &backend{}
	rest := NewRESTMiddleware(l)(be)
	gql := NewGraphQLMiddleware(l, playground())(be)

	for i := 0; i < 30; i++ {
		h, path := rest, restPath
		if i%2 == 1 {
			h, path = gql, graphqlPath
		}
		require.Equal(t, http.StatusOK, do(h, "POST", path, bearer(partner.token(t)), nil).Code, "partner request %d", i)
	}
	require.Equal(t, http.StatusTooManyRequests, do(rest, "POST", restPath, bearer(partner.token(t)), nil).Code, "the override is still a limit")

	for i := 0; i < 5; i++ {
		require.Equal(t, http.StatusOK, do(rest, "POST", restPath, bearer(other.token(t)), nil).Code, "other request %d", i)
	}
	require.Equal(t, http.StatusTooManyRequests, do(rest, "POST", restPath, bearer(other.token(t)), nil).Code, "other issuers stay at issuerPerMinute")
	require.Equal(t, 35, be.hits)
}

// A partner token is not an exemption: the concurrency cap still applies.
func TestIssuerOverrideKeepsConcurrencyCap(t *testing.T) {
	partner := newTestIssuer(t)
	l := NewLimiter(Limits{MaxConcurrent: 1, IssuerQuotas: map[string]int{partner.addr: 100}})
	l.sem <- struct{}{} // cap exhausted
	be := &backend{}
	require.Equal(t, http.StatusServiceUnavailable, do(NewRESTMiddleware(l)(be), "POST", restPath, bearer(partner.token(t)), nil).Code)
	require.Equal(t, http.StatusServiceUnavailable, do(NewGraphQLMiddleware(l, playground())(be), "POST", graphqlPath, bearer(partner.token(t)), nil).Code)
	require.Zero(t, be.hits)
}

// The issuer's own quota replaces the per-IP quota: a partner burst from one
// host gets its full issuer quota, while other issuers on the same IP stay
// under the IP quota.
func TestIssuerOverrideReplacesIPQuota(t *testing.T) {
	partner, other := newTestIssuer(t), newTestIssuer(t)
	l := NewLimiter(Limits{IssuerPerMinute: 1000, IPEnabled: true, IPPerMinute: 3, IssuerQuotas: map[string]int{partner.addr: 10}})
	be := &backend{}
	gql := NewGraphQLMiddleware(l, playground())(be)
	for i := 0; i < 10; i++ {
		require.Equal(t, http.StatusOK, do(gql, "POST", graphqlPath, bearer(partner.token(t)), nil).Code, "partner request %d", i)
	}
	require.Equal(t, http.StatusTooManyRequests, do(gql, "POST", graphqlPath, bearer(partner.token(t)), nil).Code, "still held to its own quota")

	for i := 0; i < 3; i++ {
		require.Equal(t, http.StatusOK, do(gql, "POST", graphqlPath, bearer(other.token(t)), nil).Code, "other request %d", i)
	}
	require.Equal(t, http.StatusTooManyRequests, do(gql, "POST", graphqlPath, bearer(other.token(t)), nil).Code, "other issuers keep the IP quota")
}
