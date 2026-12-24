package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// countingMeshAPI accepts exactly one agent key on /api/v1/agents/me and
// counts every call it receives, so a test can assert how many times the
// cache actually reached the network — the whole point of the auth-failure cache.
func countingMeshAPI(t *testing.T, goodKey string, calls *int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(calls, 1)
		if r.URL.Path != "/api/v1/agents/me" || r.Header.Get("X-Agent-Key") != goodKey {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":           "11111111-1111-1111-1111-111111111111",
			"workspace_id": "22222222-2222-2222-2222-222222222222",
			"name":         "probe",
			"agent_type":   "agent",
		})
	}))
}

// ---------------------------------------------------------------------------
// Negative cache — RED CONTROL first: before the
// fix, N bad-key requests against the same key produced N calls to
// /api/v1/agents/me. Confirmed below with negTTL=0 (fallback default, still
// active) vs a deliberately-disabled cache would both show N==attempts; the
// green case (default TTL active) must show calls==1.
// ---------------------------------------------------------------------------

func TestAgentSessionCache_NegativeCacheAbsorbsRepeatedBadKey(t *testing.T) {
	var calls int64
	api := countingMeshAPI(t, "agk_good", &calls)
	defer api.Close()

	cache := &agentSessionCache{apiURL: api.URL, negTTL: time.Minute}

	const attempts = 5
	for i := 0; i < attempts; i++ {
		if _, err := cache.GetOrAuthenticate(context.Background(), "agk_bad"); err == nil {
			t.Fatalf("attempt %d: expected error for bad key, got nil", i)
		}
	}

	if got := atomic.LoadInt64(&calls); got != 1 {
		t.Errorf("%d attempts with the same bad key produced %d calls to /agents/me, want 1 (negative cache should have absorbed the other %d)", attempts, got, attempts-1)
	}
}

// A DIFFERENT bad key each time must still be rejected on its own — the
// negative cache must not accidentally treat "any bad key" as equivalent.
func TestAgentSessionCache_NegativeCacheIsPerKey(t *testing.T) {
	var calls int64
	api := countingMeshAPI(t, "agk_good", &calls)
	defer api.Close()

	cache := &agentSessionCache{apiURL: api.URL, negTTL: time.Minute}

	for _, key := range []string{"agk_bad1", "agk_bad2", "agk_bad3"} {
		if _, err := cache.GetOrAuthenticate(context.Background(), key); err == nil {
			t.Fatalf("key %s: expected error, got nil", key)
		}
	}

	if got := atomic.LoadInt64(&calls); got != 3 {
		t.Errorf("3 distinct bad keys produced %d calls to /agents/me, want 3 (one per distinct key)", got)
	}
}

// A transient gateway error (502/503/504) must NOT be cached as a rejection
// — otherwise a valid key would answer 403 for up to negTTL after Mesh API
// recovers from a blip that had nothing to do with the key itself.
func TestAgentSessionCache_TransientErrorNotNegativelyCached(t *testing.T) {
	var mode atomic.Int32 // 0 = 502, 1 = success
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode.Load() == 0 {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":           "11111111-1111-1111-1111-111111111111",
			"workspace_id": "22222222-2222-2222-2222-222222222222",
			"name":         "probe",
			"agent_type":   "agent",
		})
	}))
	defer srv.Close()

	cache := &agentSessionCache{apiURL: srv.URL, negTTL: time.Minute}

	if _, err := cache.GetOrAuthenticate(context.Background(), "agk_ok"); err == nil {
		t.Fatal("expected error on 502, got nil")
	}
	mode.Store(1)
	// If the 502 had been negatively cached, this would still fail even
	// though the key is now good and Mesh API is answering normally.
	if _, err := cache.GetOrAuthenticate(context.Background(), "agk_ok"); err != nil {
		t.Errorf("key rejected after transient 502 recovered: %v (a transient error must not poison the negative cache)", err)
	}
}

// ---------------------------------------------------------------------------
// Positive-entry TTL — a revoked key must stop working within ttl, without a
// restart. RED CONTROL: with ttl unset/zero-ish behavior removed (pre-fix),
// this would never re-check and the second call would keep succeeding
// forever.
// ---------------------------------------------------------------------------

func TestAgentSessionCache_TTLExpiryRevokesWithoutRestart(t *testing.T) {
	var allowed atomic.Bool
	allowed.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowed.Load() {
			http.Error(w, `{"error":"revoked"}`, http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":           "11111111-1111-1111-1111-111111111111",
			"workspace_id": "22222222-2222-2222-2222-222222222222",
			"name":         "probe",
			"agent_type":   "agent",
		})
	}))
	defer srv.Close()

	// A tiny TTL so the test doesn't have to sleep for the real default.
	cache := &agentSessionCache{apiURL: srv.URL, ttl: 10 * time.Millisecond}

	if _, err := cache.GetOrAuthenticate(context.Background(), "agk_key"); err != nil {
		t.Fatalf("first auth: %v", err)
	}
	// Revoke the key server-side, but the process keeps running — no restart.
	allowed.Store(false)

	// Still within TTL: served from the (now stale) positive cache.
	if _, err := cache.GetOrAuthenticate(context.Background(), "agk_key"); err != nil {
		t.Errorf("within TTL: expected cached success, got error: %v", err)
	}

	time.Sleep(20 * time.Millisecond) // past the 10ms TTL

	if _, err := cache.GetOrAuthenticate(context.Background(), "agk_key"); err == nil {
		t.Error("after TTL expiry: revoked key still authenticated — cache never re-checked it")
	}
}

// A bare &agentSessionCache{} (as existing tests in this package construct
// it) must not panic or behave as "cache nothing"/"cache forever" — TTLs
// fall back to the package defaults.
func TestAgentSessionCache_ZeroValueTTLsFallBackToDefaults(t *testing.T) {
	cache := &agentSessionCache{}
	if got := cache.sessionTTL(); got != defaultSessionCacheTTL {
		t.Errorf("sessionTTL() with zero-value ttl = %v, want default %v", got, defaultSessionCacheTTL)
	}
	if got := cache.failTTL(); got != defaultAuthFailCacheTTL {
		t.Errorf("failTTL() with zero-value negTTL = %v, want default %v", got, defaultAuthFailCacheTTL)
	}
}

// ---------------------------------------------------------------------------
// Per-IP rate limiting on /mcp and /mcp/core (streamable, via requireAgentKey)
// ---------------------------------------------------------------------------

func TestIPRateLimiter_BlocksOverBudget(t *testing.T) {
	l := newIPRateLimiter(3)
	for i := 0; i < 3; i++ {
		if !l.allow("203.0.113.1") {
			t.Fatalf("attempt %d within budget was blocked", i+1)
		}
	}
	if l.allow("203.0.113.1") {
		t.Error("4th attempt within the same window should have been blocked")
	}
	// A different IP has its own independent budget.
	if !l.allow("203.0.113.2") {
		t.Error("a different IP was blocked by another IP's exhausted budget")
	}
}

func TestIPRateLimiter_ZeroRPMDisables(t *testing.T) {
	l := newIPRateLimiter(0)
	for i := 0; i < 100; i++ {
		if !l.allow("203.0.113.1") {
			t.Fatalf("rpm=0 should disable limiting, but attempt %d was blocked", i+1)
		}
	}
}

// RED CONTROL then GREEN: without checkAuthRateLimit gating the call, N
// distinct-bad-key requests from one IP would each reach /agents/me (the
// exact "нагрузку на Mesh API стало проще раскачать" scenario from the original
// request). With the limiter, requests beyond the
// per-minute budget are rejected 429 and never call GetOrAuthenticate.
func TestRequireAgentKey_RateLimitsPerIP(t *testing.T) {
	var calls int64
	api := countingMeshAPI(t, "agk_good", &calls)
	defer api.Close()

	cache := &agentSessionCache{apiURL: api.URL, negTTL: time.Millisecond} // don't let neg-cache mask the rate limiter
	// Budget covers the priming call PLUS 3 bad-key attempts (4 total) — see
	// the comment at each step below for how it's spent.
	limiter := newIPRateLimiter(4)

	handler := requireAgentKey(cache, limiter, "test", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	ts := httptest.NewServer(handler)
	defer ts.Close()

	get := func(key string) int {
		req, _ := http.NewRequest(http.MethodGet, ts.URL, nil)
		req.Header.Set("X-Agent-Key", key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	// Cache the good key FIRST, before it's known good it still competes
	// for budget like any other not-yet-cached key (spends 1/4) — this is
	// the case the fix (peekValid) exists for AFTER this point: ordinary
	// Streamable HTTP traffic re-authenticates on every request with an
	// already-known-good key, and from here on must never compete for the
	// same budget that bounds attempts against a NOT-yet-cached key.
	if code := get("agk_good"); code != http.StatusOK {
		t.Fatalf("priming call with the good key: got %d, want 200", code)
	}
	if got := atomic.LoadInt64(&calls); got != 1 {
		t.Fatalf("calls to /agents/me after priming = %d, want 1", got)
	}

	// 3 distinct bad (not-yet-cached) keys spend the remaining 3/4 budget,
	// each reaching /agents/me and getting their real 403.
	for i, key := range []string{"agk_bad1", "agk_bad2", "agk_bad3"} {
		if code := get(key); code != http.StatusForbidden {
			t.Fatalf("attempt %d (%s): got %d, want 403", i+1, key, code)
		}
	}
	if got := atomic.LoadInt64(&calls); got != 4 { // 1 priming + 3 bad-key attempts
		t.Fatalf("calls to /agents/me after 1 priming + 3 budgeted bad-key attempts = %d, want 4", got)
	}

	// Budget is now fully spent (4/4). A 4th bad key must be rejected 429
	// WITHOUT reaching /agents/me.
	if code := get("agk_bad4"); code != http.StatusTooManyRequests {
		t.Errorf("bad-key attempt over budget: got %d, want 429", code)
	}
	if got := atomic.LoadInt64(&calls); got != 4 {
		t.Errorf("calls to /agents/me after the over-budget attempt = %d, want still 4 (429 must short-circuit before authenticating)", got)
	}

	// The per-IP budget is now fully spent on bad keys. The already-cached
	// good key must STILL work — it never competes for that budget at all,
	// because peekValid() short-circuits checkAuthRateLimit for a request
	// presenting a key the cache already knows is good.
	if code := get("agk_good"); code != http.StatusOK {
		t.Errorf("already-cached good key after budget exhausted by bad keys: got %d, want 200 (a valid cached key must not be rate-limited)", code)
	}
	if got := atomic.LoadInt64(&calls); got != 4 {
		t.Errorf("calls to /agents/me after the cached-good-key request = %d, want still 4 (a cache hit must never touch /agents/me)", got)
	}
}

// A key that is NOT yet cached still spends rate-limit budget even if it
// will turn out to be valid — the budget is spent on "is this key known
// good", not on the outcome. Only after the first success is it exempt (see
// TestRequireAgentKey_RateLimitsPerIP above). This matches evc-mesh's own
// /auth/login limiter, which also gates the attempt before the outcome is
// known.
func TestRequireAgentKey_UnknownGoodKeyStillSpendsBudgetBeforeFirstSuccess(t *testing.T) {
	var calls int64
	api := countingMeshAPI(t, "agk_good", &calls)
	defer api.Close()

	cache := &agentSessionCache{apiURL: api.URL}
	limiter := newIPRateLimiter(1)

	handler := requireAgentKey(cache, limiter, "test", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	ts := httptest.NewServer(handler)
	defer ts.Close()

	get := func(key string) int {
		req, _ := http.NewRequest(http.MethodGet, ts.URL, nil)
		req.Header.Set("X-Agent-Key", key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	// Budget of 1, spent by a bad key first.
	if code := get("agk_bad"); code != http.StatusForbidden {
		t.Fatalf("bad key: got %d, want 403", code)
	}
	// The good key has never been seen/cached yet, so it still competes for
	// the (now exhausted) budget.
	if code := get("agk_good"); code != http.StatusTooManyRequests {
		t.Errorf("never-before-seen good key over budget: got %d, want 429", code)
	}
}

func TestParseTrustedProxies_InvalidEntriesIgnoredSafely(t *testing.T) {
	tp := parseTrustedProxies(" , not-an-ip , 999.999.999.999 , 192.0.2.1/99 , 127.0.0.1 , 198.51.100.0/24 ")
	if len(tp.prefixes) != 2 {
		t.Fatalf("got %d prefixes, want 2 valid ones", len(tp.prefixes))
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "198.51.100.42:8080"
	req.Header.Set("X-Forwarded-For", "203.0.113.10")
	if got := clientIP(req, tp); got != "203.0.113.10" {
		t.Errorf("trusted CIDR peer: clientIP() = %q, want 203.0.113.10", got)
	}

	// All-invalid config must never fail open.
	empty := parseTrustedProxies("bogus, 203.0.113.1/33")
	req.RemoteAddr = "127.0.0.1:12345"
	if got := clientIP(req, empty); got != "127.0.0.1" {
		t.Errorf("all-invalid trusted proxies must ignore XFF: got %q, want 127.0.0.1", got)
	}
}

func TestClientIP_IgnoresForwardedHeadersWithoutTrustedProxy(t *testing.T) {
	for name, tp := range map[string]*trustedProxies{
		"nil":   nil,
		"empty": parseTrustedProxies(""),
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "127.0.0.1:12345"
			req.Header.Set("X-Forwarded-For", "203.0.113.9")
			req.Header.Set("X-Real-Ip", "203.0.113.10")
			if got := clientIP(req, tp); got != "127.0.0.1" {
				t.Errorf("clientIP() = %q, want 127.0.0.1 (headers must be ignored)", got)
			}
		})
	}
}

func TestClientIP_IgnoresSpoofedHeadersFromUntrustedPeer(t *testing.T) {
	tp := parseTrustedProxies("127.0.0.1, 198.51.100.0/24")
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.77:54321"
	req.Header.Set("X-Forwarded-For", "192.0.2.5, 127.0.0.1")
	req.Header.Set("X-Real-Ip", "192.0.2.6")
	if got := clientIP(req, tp); got != "203.0.113.77" {
		t.Errorf("untrusted peer spoofed XFF/X-Real-Ip: got %q, want 203.0.113.77", got)
	}
}

func TestClientIP_TrustedProxyParsesXFFRightToLeft(t *testing.T) {
	tp := parseTrustedProxies("127.0.0.1, 198.51.100.0/24")

	t.Run("skips trusted hops and ignores spoofed leftmost XFF", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("X-Forwarded-For", "192.0.2.1, 203.0.113.9, 198.51.100.12, 127.0.0.1")
		if got := clientIP(req, tp); got != "203.0.113.9" {
			t.Errorf("clientIP() = %q, want 203.0.113.9 (rightmost untrusted XFF)", got)
		}
	})

	t.Run("multiple XFF headers parsed right to left", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Add("X-Forwarded-For", "192.0.2.1")
		req.Header.Add("X-Forwarded-For", "203.0.113.15, 198.51.100.3")
		if got := clientIP(req, tp); got != "203.0.113.15" {
			t.Errorf("clientIP() = %q, want 203.0.113.15", got)
		}
	})

	t.Run("all XFF hops trusted falls back to valid X-Real-Ip", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("X-Forwarded-For", "198.51.100.2, 127.0.0.1")
		req.Header.Set("X-Real-Ip", "203.0.113.21")
		if got := clientIP(req, tp); got != "203.0.113.21" {
			t.Errorf("clientIP() = %q, want 203.0.113.21 from X-Real-Ip", got)
		}
	})

	t.Run("invalid XFF and invalid X-Real-Ip fall back to peer IP", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("X-Forwarded-For", "203.0.113.9, not-an-ip")
		req.Header.Set("X-Real-Ip", "still-invalid")
		if got := clientIP(req, tp); got != "127.0.0.1" {
			t.Errorf("clientIP() = %q, want peer 127.0.0.1", got)
		}
	})

	t.Run("invalid XFF does not fall back to spoofed X-Real-Ip", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("X-Forwarded-For", "203.0.113.9, garbage-hop")
		req.Header.Set("X-Real-Ip", "192.0.2.99")
		if got := clientIP(req, tp); got != "127.0.0.1" {
			t.Errorf("invalid XFF fell back to X-Real-Ip: got %q, want peer 127.0.0.1", got)
		}
	})

	t.Run("trusted proxy IP in X-Real-Ip is skipped in favour of peer IP", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("X-Forwarded-For", "198.51.100.2, 127.0.0.1")
		req.Header.Set("X-Real-Ip", "198.51.100.5")
		if got := clientIP(req, tp); got != "127.0.0.1" {
			t.Errorf("clientIP() = %q, want peer 127.0.0.1", got)
		}
	})

	t.Run("IPv6 XFF and trusted IPv6 CIDR", func(t *testing.T) {
		tp6 := parseTrustedProxies("2001:db8:1::/48")
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "[2001:db8:1::2]:443"
		req.Header.Set("X-Forwarded-For", "2001:db8:2::99, 2001:db8::10, 2001:db8:1::5")
		if got := clientIP(req, tp6); got != "2001:db8::10" {
			t.Errorf("IPv6 XFF: clientIP() = %q, want 2001:db8::10", got)
		}
	})

	t.Run("IPv4-mapped IPv6 CIDR unmapped in trustedProxies", func(t *testing.T) {
		tp4in6 := parseTrustedProxies("::ffff:198.51.100.0/120")
		for _, peer := range []string{"198.51.100.5:8080", "[::ffff:198.51.100.5]:8080"} {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = peer
			req.Header.Set("X-Forwarded-For", "203.0.113.44")
			if got := clientIP(req, tp4in6); got != "203.0.113.44" {
				t.Errorf("peer %s with IPv4-mapped IPv6 CIDR: got %q, want 203.0.113.44", peer, got)
			}
		}
	})

	t.Run("zoned IPv6 RemoteAddr is rejected cleanly", func(t *testing.T) {
		tp6 := parseTrustedProxies("fe80::/10")
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "[fe80::1%eth0]:1234"
		req.Header.Set("X-Forwarded-For", "203.0.113.77")
		if got := clientIP(req, tp6); got != "[fe80::1%eth0]:1234" {
			t.Errorf("zoned RemoteAddr should not match trustedProxies: got %q", got)
		}
	})
}

func TestClientIP_FallsBackToRemoteAddr(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "198.51.100.7:54321"
	if got := clientIP(req, nil); got != "198.51.100.7" {
		t.Errorf("clientIP() = %q, want 198.51.100.7 from RemoteAddr", got)
	}
}

func TestCheckAuthRateLimit_UntrustedSpoofingUsesPeerIP(t *testing.T) {
	limiter := newIPRateLimiterWithTrustedProxies(2, parseTrustedProxies("127.0.0.1"))
	defer limiter.Close()

	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sse", nil)
		req.RemoteAddr = "203.0.113.50:4444"
		req.Header.Set("X-Forwarded-For", "192.0.2."+string(rune('1'+i)))
		if !checkAuthRateLimit(rec, req, limiter) {
			t.Fatalf("attempt %d unexpectedly blocked", i+1)
		}
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sse", nil)
	req.RemoteAddr = "203.0.113.50:4444"
	req.Header.Set("X-Forwarded-For", "192.0.2.99")
	if checkAuthRateLimit(rec, req, limiter) || rec.Code != http.StatusTooManyRequests {
		t.Fatalf("3rd attempt from same untrusted peer with spoofed XFF must be 429, got code=%d", rec.Code)
	}
}

func TestIPRateLimiter_CapsBucketsSweepingExpiredFirst(t *testing.T) {
	nowWindow := time.Now().Unix() / 60
	l := &ipRateLimiter{
		buckets: map[string]*ipBucket{
			"192.0.2.1": {windowStart: nowWindow - 2, count: 1, seq: 1},
			"192.0.2.2": {windowStart: nowWindow, count: 1, seq: 2},
			"192.0.2.3": {windowStart: nowWindow, count: 1, seq: 3},
		},
		rpm:        5,
		maxBuckets: 3,
		nextSeq:    3,
	}

	// Inserting a 4th IP should sweep expired 192.0.2.1 first and preserve active 192.0.2.2 & 192.0.2.3.
	if !l.allow("192.0.2.4") {
		t.Fatal("expected allow for 192.0.2.4")
	}
	if len(l.buckets) != 3 {
		t.Fatalf("len(buckets) = %d, want 3", len(l.buckets))
	}
	if _, ok := l.buckets["192.0.2.1"]; ok {
		t.Error("expired bucket 192.0.2.1 should have been swept first")
	}
	if _, ok := l.buckets["192.0.2.2"]; !ok {
		t.Error("active bucket 192.0.2.2 was evicted prematurely instead of expired bucket")
	}

	// When all buckets are active, inserting another evicts the oldest active bucket (seq 2 -> 192.0.2.2).
	if !l.allow("192.0.2.5") {
		t.Fatal("expected allow for 192.0.2.5")
	}
	if len(l.buckets) != 3 {
		t.Fatalf("len(buckets) = %d, want 3", len(l.buckets))
	}
	if _, ok := l.buckets["192.0.2.2"]; ok {
		t.Error("oldest active bucket 192.0.2.2 should have been evicted at cap")
	}
	if _, ok := l.buckets["192.0.2.5"]; !ok {
		t.Error("newly inserted bucket 192.0.2.5 missing")
	}
}

func TestIPRateLimiter_CloseStopsLoopIdempotently(t *testing.T) {
	l := newIPRateLimiter(10)
	l.Close()
	l.Close()
	select {
	case <-l.stopCh:
	default:
		t.Error("expected stopCh to be closed after Close()")
	}
}

// Sanity: mcpserver.AgentSession must round-trip through the cache without
// nil-pointer surprises when a test builds one directly (guards against a
// refactor of sessionCacheEntry accidentally storing the wrong pointer).
func TestAgentSessionCache_ReturnsSameSessionData(t *testing.T) {
	var calls int64
	api := countingMeshAPI(t, "agk_good", &calls)
	defer api.Close()

	cache := &agentSessionCache{apiURL: api.URL}
	s1, err := cache.GetOrAuthenticate(context.Background(), "agk_good")
	if err != nil {
		t.Fatalf("GetOrAuthenticate: %v", err)
	}
	s2, err := cache.GetOrAuthenticate(context.Background(), "agk_good")
	if err != nil {
		t.Fatalf("GetOrAuthenticate (cached): %v", err)
	}
	if s1.AgentID != s2.AgentID {
		t.Errorf("cached session AgentID = %v, want %v", s2.AgentID, s1.AgentID)
	}
}
