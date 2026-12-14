package auth

import (
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/httprate"
	"github.com/iotexproject/iotex-analyser-api/config"
)

var (
	// whitelistID is the built-in whitelist, used when rateLimit.whitelist is
	// not configured.
	whitelistID = []string{
		"io1k768lhjwwf89qd4fqt6gpheqvzqfz7mxept4tp",
		"io1qe0pzeypsjrcrrnt5u2w3kqtj9cc446c0gwss7",
		"io149jw3s2uqk74txgnmvx09kuhva5jm0rj9sulnm", // iotexscan-v4 service key
		"io1gcnyf5hkw2jjrn0hd28ztx0jxpmcakrzpnajzd", // web services key, 2026-12
	}
)

// IsWhitelistedIssuer reports whether an issuer address is on the built-in
// whitelist. Requests are checked against Limiter.whitelisted, which uses the
// configured whitelist when there is one.
func IsWhitelistedIssuer(addr string) bool {
	for _, id := range whitelistID {
		if strings.EqualFold(id, addr) {
			return true
		}
	}
	return false
}

// Defaults applied when a limit is left unset (zero or negative) in the config.
const (
	defaultIssuerPerMinute = 5
	defaultIPPerMinute     = 120
	defaultIPHeader        = "X-Real-IP"
	defaultMaxConcurrent   = 64
	defaultMaxTrackedKeys  = 100000
	defaultMaxBodyBytes    = 64 * 1024
	window                 = time.Minute
)

// Limits are the rate-limit settings. See config.RateLimit for what each means.
type Limits struct {
	IssuerPerMinute int
	IPEnabled       bool
	IPPerMinute     int
	IPHeader        string
	// MaxConcurrent caps requests executing at once from non-whitelisted
	// callers and the unauthenticated endpoints (0: default, <0: no cap).
	MaxConcurrent int
	// MaxTrackedKeys bounds the issuer and client-IP counters (LRU eviction).
	MaxTrackedKeys int
	// GraphQLMaxBodyBytes bounds the size of one /graphql request body or
	// query string.
	GraphQLMaxBodyBytes int64
	// IssuerQuotas maps a lower-case io1 issuer address to its own
	// per-minute quota, replacing IssuerPerMinute and the per-IP quota for
	// that issuer (the concurrency cap still applies).
	// Whitelisted issuers are exempt regardless; non-positive entries are
	// ignored.
	IssuerQuotas map[string]int
	// Whitelist lists the issuer addresses exempt from every limit. Empty
	// means the built-in list.
	Whitelist []string
}

// LimitsFromConfig reads the rate-limit settings from config.Default.
func LimitsFromConfig() (Limits, error) {
	c := config.Default.RateLimit
	overrides, err := c.ParseIssuerOverrides()
	if err != nil {
		return Limits{}, err
	}
	whitelist, err := c.ParseWhitelist()
	if err != nil {
		return Limits{}, err
	}
	return Limits{
		IssuerPerMinute: c.IssuerPerMinute,
		IPEnabled:       c.IPEnabled,
		IPPerMinute:     c.IPPerMinute,
		IPHeader:        c.IPHeader,
		MaxConcurrent:   c.MaxConcurrent,
		MaxTrackedKeys:  c.MaxTrackedKeys,

		GraphQLMaxBodyBytes: config.Default.GraphQL.MaxBodyBytes,
		IssuerQuotas:        overrides,
		Whitelist:           whitelist,
	}, nil
}

// Limiter holds the quota counters shared by every entry point (REST and
// GraphQL), so one caller cannot get a fresh allowance by switching between
// them.
type Limiter struct {
	limits Limits
	issuer func(http.Handler) http.Handler
	// issuerOverride holds one quota per issuer that has its own limit,
	// keyed by lower-case address.
	issuerOverride map[string]func(http.Handler) http.Handler
	// whitelist holds the configured whitelist, keyed by lower-case address;
	// nil means the built-in list.
	whitelist map[string]bool
	ip        func(http.Handler) http.Handler
	// sem holds one token per in-flight request; nil means no cap.
	sem chan struct{}
}

// NewLimiter builds a Limiter. Unset (non-positive) numbers and an empty
// header name fall back to the defaults.
func NewLimiter(l Limits) *Limiter {
	if l.IssuerPerMinute <= 0 {
		l.IssuerPerMinute = defaultIssuerPerMinute
	}
	if l.IPPerMinute <= 0 {
		l.IPPerMinute = defaultIPPerMinute
	}
	if l.IPHeader == "" {
		l.IPHeader = defaultIPHeader
	}
	if l.MaxConcurrent == 0 {
		l.MaxConcurrent = defaultMaxConcurrent
	}
	if l.MaxTrackedKeys <= 0 {
		l.MaxTrackedKeys = defaultMaxTrackedKeys
	}
	if l.GraphQLMaxBodyBytes <= 0 {
		l.GraphQLMaxBodyBytes = defaultMaxBodyBytes
	}
	lim := &Limiter{limits: l, issuerOverride: map[string]func(http.Handler) http.Handler{}}
	if len(l.Whitelist) > 0 {
		lim.whitelist = make(map[string]bool, len(l.Whitelist))
		for _, addr := range l.Whitelist {
			lim.whitelist[strings.ToLower(strings.TrimSpace(addr))] = true
		}
	}
	for addr, n := range l.IssuerQuotas {
		if n <= 0 {
			continue
		}
		key := "issuer:" + strings.ToLower(addr)
		lim.issuerOverride[strings.ToLower(addr)] = httprate.Limit(n, window, httprate.WithLimitCounter(newBoundedCounter(1)), httprate.WithKeyFuncs(func(*http.Request) (string, error) {
			return key, nil
		}))
	}
	if l.MaxConcurrent > 0 {
		lim.sem = make(chan struct{}, l.MaxConcurrent)
	}
	// The issuer quota is keyed by the issuer *address*, never by the raw
	// Authorization header: every ECDSA signature differs, so keying on the
	// header would hand out a new bucket per token.
	lim.issuer = httprate.Limit(l.IssuerPerMinute, window, httprate.WithLimitCounter(newBoundedCounter(l.MaxTrackedKeys)), httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
		if c, ok := r.Context().Value(TokenCtxKey).(*Claims); ok {
			return "issuer:" + strings.ToLower(c.Address), nil
		}
		// Unreachable when used through the middlewares here; fail closed into
		// a single shared bucket rather than skipping the limit.
		return "issuer:", nil
	}))
	if l.IPEnabled {
		lim.ip = httprate.Limit(l.IPPerMinute, window, httprate.WithLimitCounter(newBoundedCounter(l.MaxTrackedKeys)), httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
			return "ip:" + ClientIP(r, l.IPHeader), nil
		}))
	}
	return lim
}

// Limits returns the effective settings, with defaults filled in.
func (l *Limiter) Limits() Limits { return l.limits }

// whitelisted reports whether an issuer address is exempt from every limit:
// on the configured whitelist if there is one, else on the built-in list.
func (l *Limiter) whitelisted(addr string) bool {
	if l.whitelist != nil {
		return l.whitelist[strings.ToLower(addr)]
	}
	return IsWhitelistedIssuer(addr)
}

// WhitelistSize returns how many issuers are whitelisted and whether the list
// comes from the config (true) or is the built-in one.
func (l *Limiter) WhitelistSize() (int, bool) {
	if l.whitelist != nil {
		return len(l.whitelist), true
	}
	return len(whitelistID), false
}

// byIP applies the per-client-IP quota when it is enabled, and is a
// pass-through otherwise.
func (l *Limiter) byIP(next http.Handler) http.Handler {
	if l.ip == nil {
		return next
	}
	return l.ip(next)
}

// concurrent caps how many requests run at once, whoever they claim to be: a
// request that finds every slot taken gets 503 instead of queueing. It does not
// depend on the client address or on the issuer, so neither rotating IP
// headers nor minting new signing keys gets around it.
func (l *Limiter) concurrent(next http.Handler) http.Handler {
	if l.sem == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case l.sem <- struct{}{}:
			defer func() { <-l.sem }()
			next.ServeHTTP(w, r)
		default:
			w.Header().Set("Retry-After", "1")
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		}
	})
}

// anonymous guards endpoints that need no token: per-IP quota (if enabled),
// then the concurrency cap.
func (l *Limiter) anonymous(next http.Handler) http.Handler {
	return l.byIP(l.concurrent(next))
}

// byIssuerAndIP guards an authenticated, non-whitelisted request: per-IP quota
// (if enabled), per-issuer quota, then the concurrency cap. An issuer with its
// own quota is held to that quota instead of the per-IP one, then the
// concurrency cap.
func (l *Limiter) byIssuerAndIP(next http.Handler) http.Handler {
	inner := l.concurrent(next)
	byDefault := l.byIP(l.issuer(inner))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, ok := r.Context().Value(TokenCtxKey).(*Claims); ok {
			if o, ok := l.issuerOverride[strings.ToLower(c.Address)]; ok {
				o(inner).ServeHTTP(w, r)
				return
			}
		}
		byDefault.ServeHTTP(w, r)
	})
}

// ClientIP returns the caller's address for rate limiting. It prefers the
// value of header (set by the reverse proxy) when that parses as an IP, and
// otherwise falls back to the connection's RemoteAddr. IPv6 addresses are
// reduced to their /64 prefix so a host cannot rotate through its own subnet.
//
// The header is only trustworthy when every request reaches this service via a
// proxy that overwrites it; see the README before enabling the IP quota.
func ClientIP(r *http.Request, header string) string {
	ip := ""
	if header != "" {
		v := strings.TrimSpace(r.Header.Get(header))
		if parsed := net.ParseIP(v); parsed != nil {
			ip = parsed.String()
		}
	}
	if ip == "" {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		if parsed := net.ParseIP(host); parsed != nil {
			ip = parsed.String()
		} else {
			ip = host
		}
	}
	if parsed := net.ParseIP(ip); parsed != nil && parsed.To4() == nil {
		return parsed.Mask(net.CIDRMask(64, 128)).String()
	}
	return ip
}
