package main

import (
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// defaultAuthFailRPM is the per-IP budget for HTTP requests that need a
// fresh agent-key authentication (SSE connect, streamable /mcp and
// /mcp/core) — not for already-cached, previously-successful keys, which
// never reach this limiter at all (agentSessionCache.GetOrAuthenticate
// serves those from memory). Modeled on evc-mesh's own in-memory rate
// limiter (internal/middleware/ratelimit.go, the fallback RateLimit() uses
// when RedisClient is nil) — the closest existing precedent for "cheap
// public endpoint, brute-forceable, no Redis available": mesh-mcp is a
// standalone binary with no Redis client of its own. Override via
// MESH_MCP_AUTH_FAIL_RPM; 0 or negative disables limiting entirely.
const defaultAuthFailRPM = 20

// defaultMaxRateLimitBuckets caps the number of tracked IP buckets in
// ipRateLimiter so a flood of distinct source IPs cannot grow memory
// without bound between background sweeps.
const defaultMaxRateLimitBuckets = 10000

// trustedProxies holds parsed IP/CIDR entries from MESH_MCP_TRUSTED_PROXIES.
// Empty/nil trusts no proxies and causes forwarding headers to be ignored.
type trustedProxies struct {
	prefixes []netip.Prefix
}

// parseTrustedProxies parses a comma-separated list of IPs and/or CIDRs.
// Invalid entries are logged as warnings and ignored; parsing never fails open.
func parseTrustedProxies(raw string) *trustedProxies {
	var prefixes []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			p, err := netip.ParsePrefix(entry)
			if err != nil {
				log.Printf("WARNING: ignoring invalid MESH_MCP_TRUSTED_PROXIES CIDR %q: %v", entry, err)
				continue
			}
			p = p.Masked()
			if p.Addr().Is4In6() && p.Bits() >= 96 {
				p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96).Masked()
			}
			prefixes = append(prefixes, p)
			continue
		}
		addr, err := netip.ParseAddr(entry)
		if err != nil || addr.Zone() != "" {
			log.Printf("WARNING: ignoring invalid MESH_MCP_TRUSTED_PROXIES IP %q: %v", entry, err)
			continue
		}
		unmapped := addr.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(unmapped, unmapped.BitLen()))
	}
	return &trustedProxies{prefixes: prefixes}
}

func (tp *trustedProxies) contains(ip netip.Addr) bool {
	if tp == nil || len(tp.prefixes) == 0 || !ip.IsValid() {
		return false
	}
	unmapped := ip.Unmap()
	for _, p := range tp.prefixes {
		if p.Contains(ip) || p.Contains(unmapped) {
			return true
		}
	}
	return false
}

// parseRemoteAddrIP extracts the peer IP address from r.RemoteAddr.
func parseRemoteAddrIP(remoteAddr string) (netip.Addr, string) {
	s := strings.TrimSpace(remoteAddr)
	if s == "" {
		return netip.Addr{}, ""
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		if ap.Addr().Zone() != "" {
			return netip.Addr{}, s
		}
		ip := ap.Addr().Unmap()
		return ip, ip.String()
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	if ip, err := netip.ParseAddr(s); err == nil && ip.Zone() == "" {
		ip = ip.Unmap()
		return ip, ip.String()
	}
	return netip.Addr{}, s
}

// ipRateLimiter is an in-memory, fixed-window (1 minute), per-IP counter
// gating HTTP requests that need to authenticate a not-yet-cached agent
// key. It exists because the Streamable HTTP transport re-authenticates on
// every single request (main.go's streamOpts sets WithStateLess(true)):
// before this, a caller looping through bad or unknown agent keys forced
// one GET /api/v1/agents/me per request, 1:1, against Mesh API — SSE's
// agentSessionCache can't absorb that because it only ever caches SUCCESS
// (see GetOrAuthenticate's negTTL comment for the same problem approached
// from the caching side).
type ipRateLimiter struct {
	mu         sync.Mutex
	buckets    map[string]*ipBucket
	rpm        int
	maxBuckets int
	trusted    *trustedProxies
	nextSeq    uint64
	stopCh     chan struct{}
	closeOnce  sync.Once
}

type ipBucket struct {
	windowStart int64 // time.Now().Unix() / 60
	count       int
	seq         uint64
}

// newIPRateLimiter builds a limiter with no trusted proxies and, when rpm > 0,
// starts a background goroutine that evicts idle buckets until Close is called.
// rpm <= 0 means "disabled": allow() always returns true and nothing is tracked,
// so MESH_MCP_AUTH_FAIL_RPM=0 is a clean escape hatch without a redeploy.
func newIPRateLimiter(rpm int) *ipRateLimiter {
	return newIPRateLimiterWithTrustedProxies(rpm, nil)
}

func newIPRateLimiterWithTrustedProxies(rpm int, trusted *trustedProxies) *ipRateLimiter {
	l := &ipRateLimiter{
		buckets:    make(map[string]*ipBucket),
		rpm:        rpm,
		maxBuckets: defaultMaxRateLimitBuckets,
		trusted:    trusted,
		stopCh:     make(chan struct{}),
	}
	if rpm > 0 {
		go l.evictIdleLoop()
	}
	return l
}

// Close stops the background eviction goroutine cleanly.
func (l *ipRateLimiter) Close() {
	if l == nil {
		return
	}
	l.closeOnce.Do(func() {
		if l.stopCh != nil {
			close(l.stopCh)
		}
	})
}

func (l *ipRateLimiter) bucketCap() int {
	if l.maxBuckets > 0 {
		return l.maxBuckets
	}
	return defaultMaxRateLimitBuckets
}

func (l *ipRateLimiter) clientIP(r *http.Request) string {
	if l == nil {
		return clientIP(r, nil)
	}
	return clientIP(r, l.trusted)
}

// allow reports whether ip is still within its per-minute budget. Counts
// this call as one of the attempts — the caller must not call allow() and
// then skip the attempt it was checking for, or the budget undercounts.
func (l *ipRateLimiter) allow(ip string) bool {
	if l == nil || l.rpm <= 0 {
		return true
	}
	window := time.Now().Unix() / 60

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = make(map[string]*ipBucket)
	}
	b, ok := l.buckets[ip]
	if !ok {
		l.evictForCapLocked(window)
		l.nextSeq++
		b = &ipBucket{windowStart: window, seq: l.nextSeq}
		l.buckets[ip] = b
	} else if b.windowStart != window {
		l.nextSeq++
		b = &ipBucket{windowStart: window, seq: l.nextSeq}
		l.buckets[ip] = b
	}
	b.count++
	return b.count <= l.rpm
}

func (l *ipRateLimiter) evictForCapLocked(window int64) {
	capLimit := l.bucketCap()
	if len(l.buckets) < capLimit {
		return
	}
	for k, b := range l.buckets {
		if b.windowStart < window {
			delete(l.buckets, k)
		}
	}
	for len(l.buckets) >= capLimit {
		var oldestKey string
		var oldestBucket *ipBucket
		for k, b := range l.buckets {
			if oldestBucket == nil || b.windowStart < oldestBucket.windowStart ||
				(b.windowStart == oldestBucket.windowStart && b.seq < oldestBucket.seq) {
				oldestKey = k
				oldestBucket = b
			}
		}
		if oldestBucket == nil {
			break
		}
		delete(l.buckets, oldestKey)
	}
}

// over reports whether ip has already used up its budget for the current
// window, without counting a new attempt. It is the check for callers that
// charge the budget only after the fact (see requireCredential: an OAuth token
// costs budget when it is REJECTED, not when it is verified).
func (l *ipRateLimiter) over(ip string) bool {
	if l == nil || l.rpm <= 0 {
		return false
	}
	window := time.Now().Unix() / 60
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[ip]
	return ok && b.windowStart == window && b.count >= l.rpm
}

func (l *ipRateLimiter) evictIdleLoop() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-l.stopCh:
			return
		case <-ticker.C:
			cutoff := time.Now().Unix()/60 - 2
			l.mu.Lock()
			for ip, b := range l.buckets {
				if b.windowStart < cutoff {
					delete(l.buckets, ip)
				}
			}
			l.mu.Unlock()
		}
	}
}

// clientIP resolves the caller IP address from r.
// Forwarding headers (X-Forwarded-For, X-Real-Ip) are honoured ONLY when the
// direct peer IP from r.RemoteAddr is in trusted; otherwise they are ignored
// completely so an untrusted client cannot spoof its rate-limit identity.
// When peer IS trusted, X-Forwarded-For is scanned from right to left,
// skipping any trusted proxy IPs and returning the rightmost untrusted valid
// IP (falling back to X-Real-Ip if a valid IP, else the peer IP).
func clientIP(r *http.Request, trusted *trustedProxies) string {
	if r == nil {
		return ""
	}
	peerAddr, peerStr := parseRemoteAddrIP(r.RemoteAddr)
	if !trusted.contains(peerAddr) {
		return peerStr
	}

	xffValues := r.Header.Values("X-Forwarded-For")
	for hi := len(xffValues) - 1; hi >= 0; hi-- {
		parts := strings.Split(xffValues[hi], ",")
		for pi := len(parts) - 1; pi >= 0; pi-- {
			entry := strings.TrimSpace(parts[pi])
			if entry == "" {
				continue
			}
			ip, err := netip.ParseAddr(entry)
			if err != nil || ip.Zone() != "" {
				return peerStr
			}
			ip = ip.Unmap()
			if trusted.contains(ip) {
				continue
			}
			return ip.String()
		}
	}

	if xrip := strings.TrimSpace(r.Header.Get("X-Real-Ip")); xrip != "" {
		if ip, err := netip.ParseAddr(xrip); err == nil && ip.Zone() == "" {
			ip = ip.Unmap()
			if !trusted.contains(ip) {
				return ip.String()
			}
		}
	}
	return peerStr
}

// checkAuthRateLimit rejects a request whose source IP has exhausted its
// per-minute authentication-attempt budget, writing 429 and returning
// false. A nil limiter (rate limiting disabled, or a test that doesn't care)
// always allows. The whole point is to reject BEFORE GetOrAuthenticate runs
// — callers must check this first and skip the auth call entirely on false.
func checkAuthRateLimit(w http.ResponseWriter, r *http.Request, limiter *ipRateLimiter) bool {
	if limiter == nil {
		return true
	}
	if limiter.allow(limiter.clientIP(r)) {
		return true
	}
	w.Header().Set("Retry-After", "60")
	http.Error(w, "Too many authentication attempts from this address, retry in a minute", http.StatusTooManyRequests)
	return false
}

// envIntOrDefault parses the environment variable name as an int, returning
// def if it is unset or not a valid integer. Unlike envDurationMinutes/
// envDurationSeconds below, this does NOT reject <= 0 — callers that treat
// 0/negative as a meaningful "disabled" value (e.g. MESH_MCP_AUTH_FAIL_RPM)
// need it to pass through.
func envIntOrDefault(name string, def int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return n
}

// envDurationMinutes/envDurationSeconds resolve name to a Duration, falling
// back to def when unset, non-numeric, or <= 0. Both TTL env vars this repo
// defines (MESH_MCP_SESSION_CACHE_TTL_MIN, MESH_MCP_AUTH_FAIL_CACHE_SEC) are
// cache lifetimes: a 0 or negative value is ambiguous between "cache nothing"
// and "cache forever" depending on which zero-check reads it, so it's safer
// to just fall back to a known-good default than let a malformed env var
// pick one of those two very different behaviors implicitly.
func envDurationMinutes(name string, def time.Duration) time.Duration {
	n := envIntOrDefault(name, -1)
	if n <= 0 {
		return def
	}
	return time.Duration(n) * time.Minute
}

func envDurationSeconds(name string, def time.Duration) time.Duration {
	n := envIntOrDefault(name, -1)
	if n <= 0 {
		return def
	}
	return time.Duration(n) * time.Second
}
