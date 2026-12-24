package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mcpserver "github.com/entire-vc/evc-mesh-mcp/internal/mcp"
	sdkserver "github.com/mark3labs/mcp-go/server"
)

// TestVersionFlag_PrintsBuildSHA builds the binary with an injected BuildSHA
// and confirms `--version`/`-version` print exactly that SHA and exit 0
// without requiring MESH_AGENT_KEY or network access
// (the flag didn't exist at all, so an agent had no way to tell an installed
// binary's origin short of `strings` on the host).
func TestVersionFlag_PrintsBuildSHA(t *testing.T) {
	bin := t.TempDir() + "/mesh-mcp-version-test"
	const wantSHA = "test-sha-1234567"

	build := exec.Command("go", "build",
		"-ldflags", "-X github.com/entire-vc/evc-mesh-mcp/internal/mcp.BuildSHA="+wantSHA,
		"-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}

	for _, flag := range []string{"--version", "-version"} {
		t.Run(flag, func(t *testing.T) {
			cmd := exec.Command(bin, flag)
			cmd.Env = []string{} // deliberately no MESH_AGENT_KEY / MESH_API_URL
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s exited with error: %v\noutput: %s", flag, err, out)
			}
			got := strings.TrimSpace(string(out))
			if got != wantSHA {
				t.Errorf("%s printed %q, want %q", flag, got, wantSHA)
			}
		})
	}
}

// TestVersionFlag_DefaultsToDev is the negative control: an unpinned build
// (no -ldflags override) must print "dev", never a blank string or a stale
// SHA left over from a previous build.
func TestVersionFlag_DefaultsToDev(t *testing.T) {
	bin := t.TempDir() + "/mesh-mcp-version-dev-test"
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}

	out, err := exec.Command(bin, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("--version exited with error: %v\noutput: %s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "dev" {
		t.Errorf("unpinned build printed %q, want \"dev\"", got)
	}
}

// TestAuthenticateWithRetry_RecoversFromTransient502 is the positive control
// for the startup retry: a transient 502 on the first attempt must not kill the
// process — the retry must succeed and return the agent info, exactly like a
// second, healthy spawn would have (the lucky self-heal path
// that once worked by accident).
func TestAuthenticateWithRetry_RecoversFromTransient502(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "agent-1", "name": "alice"})
	}))
	defer srv.Close()

	origBackoff := authRetryBackoff
	authRetryBackoff = time.Millisecond
	defer func() { authRetryBackoff = origBackoff }()

	client := mcpserver.NewRESTClient(srv.URL, "agk_test")
	agentInfo, err := authenticateWithRetry(context.Background(), client)
	if err != nil {
		t.Fatalf("authenticateWithRetry returned error after a transient 502: %v", err)
	}
	if agentInfo["name"] != "alice" {
		t.Errorf("got agent info %v, want name=alice", agentInfo)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("server received %d calls, want exactly 2 (one 502, one success)", got)
	}
}

// TestAuthenticateWithRetry_DoesNotRetry401 is the negative control: a bad
// credential is a real, permanent failure and must fail immediately on the
// first attempt — retrying it would only mask a config problem behind a few
// seconds of pointless waiting.
func TestAuthenticateWithRetry_DoesNotRetry401(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"message": "invalid agent key"})
	}))
	defer srv.Close()

	origBackoff := authRetryBackoff
	authRetryBackoff = time.Millisecond
	defer func() { authRetryBackoff = origBackoff }()

	client := mcpserver.NewRESTClient(srv.URL, "agk_bad")
	_, err := authenticateWithRetry(context.Background(), client)
	if err == nil {
		t.Fatal("authenticateWithRetry succeeded on a 401, want error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("server received %d calls, want exactly 1 (no retry on 401)", got)
	}
}

// TestIsTransientAuthError classifies which failures are worth retrying.
func TestIsTransientAuthError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"502 bad gateway", &mcpserver.APIError{StatusCode: http.StatusBadGateway}, true},
		{"503 unavailable", &mcpserver.APIError{StatusCode: http.StatusServiceUnavailable}, true},
		{"504 gateway timeout", &mcpserver.APIError{StatusCode: http.StatusGatewayTimeout}, true},
		{"401 unauthorized", &mcpserver.APIError{StatusCode: http.StatusUnauthorized}, false},
		{"403 forbidden", &mcpserver.APIError{StatusCode: http.StatusForbidden}, false},
		{"404 not found", &mcpserver.APIError{StatusCode: http.StatusNotFound}, false},
		{"network error (not an APIError)", context.DeadlineExceeded, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTransientAuthError(tc.err); got != tc.want {
				t.Errorf("isTransientAuthError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// advertiseOptions — which endpoint URL the SSE handshake hands the client
// (dual-profile SSE + MESH_MCP_PUBLIC_URL wiring)
// ---------------------------------------------------------------------------

// newTestSSEServer builds an SSE server the way main() does, so the assertions
// below are about the real handshake behaviour rather than a stand-in.
func newTestSSEServer(t *testing.T, publicURL, basePath string) *sdkserver.SSEServer {
	t.Helper()
	srv := mcpserver.NewServer(mcpserver.ServerConfig{
		RESTClient: mcpserver.NewRESTClient("http://localhost:8005", ""),
		Profile:    mcpserver.ProfileCore,
	})
	return sdkserver.NewSSEServer(srv.MCPServer(), advertiseOptions(publicURL, basePath)...)
}

// ---------------------------------------------------------------------------
// agentSessionCache / serverRegistry — forwarded-origin wiring
//
// A colocated SSE transport dials apiURL over loopback (http://localhost:8005),
// which is what makes the backend's computeTaskURL/computeDocumentURL echo
// that loopback address back into every task/doc URL an SSE client receives —
// useless off the VM. These two caches are where every per-connection
// RESTClient in SSE mode gets built, so publicURL has to reach
// SetForwardedOrigin from both, not just from main()'s own sharedRestClient.
// ---------------------------------------------------------------------------

func TestAgentSessionCache_ForwardsPublicOrigin(t *testing.T) {
	var gotHost, gotProto string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Header.Get("X-Forwarded-Host")
		gotProto = r.Header.Get("X-Forwarded-Proto")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":           "11111111-1111-1111-1111-111111111111",
			"workspace_id": "22222222-2222-2222-2222-222222222222",
			"name":         "agent-a",
			"agent_type":   "agent",
		})
	}))
	defer srv.Close()

	cache := &agentSessionCache{apiURL: srv.URL, publicURL: "https://mesh.example.com"}
	if _, err := cache.GetOrAuthenticate(context.Background(), "agk_test"); err != nil {
		t.Fatalf("GetOrAuthenticate: %v", err)
	}
	if gotHost != "mesh.example.com" || gotProto != "https" {
		t.Errorf("GetOrAuthenticate did not forward publicURL: X-Forwarded-Host=%q X-Forwarded-Proto=%q", gotHost, gotProto)
	}
}

func TestServerRegistry_ForwardsPublicOrigin(t *testing.T) {
	var gotHost, gotProto string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Header.Get("X-Forwarded-Host")
		gotProto = r.Header.Get("X-Forwarded-Proto")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "task-1"})
	}))
	defer srv.Close()

	reg := &serverRegistry{apiURL: srv.URL, publicURL: "https://mesh.example.com"}
	client := reg.GetClient("agk_test")
	if _, err := client.GetTask(context.Background(), "task-1"); err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if gotHost != "mesh.example.com" || gotProto != "https" {
		t.Errorf("serverRegistry.GetClient did not forward publicURL: X-Forwarded-Host=%q X-Forwarded-Proto=%q", gotHost, gotProto)
	}

	// Cached lookups must return the same, already-configured client.
	if reg.GetClient("agk_test") != client {
		t.Error("GetClient returned a different instance on cache hit")
	}
}

// A client that connects over a published container port or a reverse proxy has
// to be told where to POST its messages. The listen address must never be the
// answer: 0.0.0.0 is a wildcard bind, not somewhere a client can dial.
func TestAdvertiseOptions_NoPublicURL_AdvertisesRelativePath(t *testing.T) {
	sse := newTestSSEServer(t, "", "")

	req := httptest.NewRequest(http.MethodGet, "/sse", http.NoBody)
	endpoint := sse.GetMessageEndpointForClient(req, "sid-1")

	if want := "/message?sessionId=sid-1"; endpoint != want {
		t.Errorf("endpoint = %q, want %q", endpoint, want)
	}
	if strings.Contains(endpoint, "0.0.0.0") {
		t.Errorf("endpoint %q leaks the wildcard bind address", endpoint)
	}
}

func TestAdvertiseOptions_NoPublicURL_CoreProfileKeepsItsBasePath(t *testing.T) {
	sse := newTestSSEServer(t, "", coreBasePath)

	req := httptest.NewRequest(http.MethodGet, "/core/sse", http.NoBody)
	endpoint := sse.GetMessageEndpointForClient(req, "sid-2")

	if want := "/core/message?sessionId=sid-2"; endpoint != want {
		t.Errorf("endpoint = %q, want %q", endpoint, want)
	}
}

func TestAdvertiseOptions_PublicURL_AdvertisesAbsoluteURL(t *testing.T) {
	sse := newTestSSEServer(t, "https://mesh.example.com/mcp", "")

	req := httptest.NewRequest(http.MethodGet, "/sse", http.NoBody)
	endpoint := sse.GetMessageEndpointForClient(req, "sid-3")

	if want := "https://mesh.example.com/mcp/message?sessionId=sid-3"; endpoint != want {
		t.Errorf("endpoint = %q, want %q", endpoint, want)
	}
}

func TestAdvertiseOptions_PublicURL_CoreProfileIsNestedUnderIt(t *testing.T) {
	sse := newTestSSEServer(t, "https://mesh.example.com/mcp", coreBasePath)

	req := httptest.NewRequest(http.MethodGet, "/core/sse", http.NoBody)
	endpoint := sse.GetMessageEndpointForClient(req, "sid-4")

	if want := "https://mesh.example.com/mcp/core/message?sessionId=sid-4"; endpoint != want {
		t.Errorf("endpoint = %q, want %q", endpoint, want)
	}
}

func TestAdvertiseOptions_PublicURL_TrailingSlashDoesNotDoubleUp(t *testing.T) {
	sse := newTestSSEServer(t, "https://mesh.example.com/mcp/", "")

	req := httptest.NewRequest(http.MethodGet, "/sse", http.NoBody)
	endpoint := sse.GetMessageEndpointForClient(req, "sid-5")

	if want := "https://mesh.example.com/mcp/message?sessionId=sid-5"; endpoint != want {
		t.Errorf("endpoint = %q, want %q", endpoint, want)
	}
}

// ---------------------------------------------------------------------------
// dialableURL — the URL printed in the startup log
// ---------------------------------------------------------------------------

func TestDialableURL(t *testing.T) {
	cases := []struct {
		name      string
		publicURL string
		host      string
		port      string
		want      string
	}{
		{"wildcard host is reported as localhost", "", "0.0.0.0", "8081", "http://localhost:8081"},
		{"ipv6 wildcard too", "", "::", "8081", "http://localhost:8081"},
		{"explicit host is kept", "", "127.0.0.1", "9000", "http://127.0.0.1:9000"},
		{"public URL wins", "https://mesh.example.com/mcp", "0.0.0.0", "8081", "https://mesh.example.com/mcp"},
		{"public URL loses its trailing slash", "https://mesh.example.com/mcp/", "0.0.0.0", "8081", "https://mesh.example.com/mcp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := dialableURL(tc.publicURL, tc.host, tc.port); got != tc.want {
				t.Errorf("dialableURL(%q, %q, %q) = %q, want %q", tc.publicURL, tc.host, tc.port, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Dual-profile server: core must register strictly fewer tools than full —
// this is the property the whole point of having two profiles rests on. A
// bare 200/OK from both SSE endpoints would hide a profile that silently
// didn't apply; this asserts on the actual registered tool count instead.
// ---------------------------------------------------------------------------

func TestDualProfileServers_CoreHasFewerToolsThanFull(t *testing.T) {
	restClient := mcpserver.NewRESTClient("http://localhost:8005", "")
	fullSrv := mcpserver.NewServer(mcpserver.ServerConfig{RESTClient: restClient, Profile: mcpserver.ProfileFull})
	coreSrv := mcpserver.NewServer(mcpserver.ServerConfig{RESTClient: restClient, Profile: mcpserver.ProfileCore})

	fullTools := fullSrv.MCPServer().ListTools()
	coreTools := coreSrv.MCPServer().ListTools()

	if len(coreTools) == 0 {
		t.Fatal("core profile registered zero tools — profile likely not wired at all")
	}
	if len(fullTools) == 0 {
		t.Fatal("full profile registered zero tools — regression unrelated to this change")
	}
	if len(coreTools) >= len(fullTools) {
		t.Errorf("core profile has %d tools, full has %d — core must be strictly smaller, otherwise routing a client to /core/sse silently gives them the full surface", len(coreTools), len(fullTools))
	}
}

// ---------------------------------------------------------------------------
// Bounded caches & registry (OOM DoS protection)
// ---------------------------------------------------------------------------

func TestAgentSessionCache_BoundsPositiveCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-Agent-Key")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":           "11111111-1111-1111-1111-111111111111",
			"workspace_id": "22222222-2222-2222-2222-222222222222",
			"name":         key,
			"agent_type":   "agent",
		})
	}))
	defer srv.Close()

	now := time.Now()
	cache := &agentSessionCache{
		apiURL:          srv.URL,
		ttl:             time.Hour,
		maxCacheEntries: 3,
		cache: map[string]sessionCacheEntry{
			"agk_expired": {session: &mcpserver.AgentSession{}, expiresAt: now.Add(-time.Minute)},
			"agk_soon":    {session: &mcpserver.AgentSession{}, expiresAt: now.Add(5 * time.Minute)},
			"agk_later":   {session: &mcpserver.AgentSession{}, expiresAt: now.Add(30 * time.Minute)},
		},
	}

	// Inserting agk_new1 at cap must sweep agk_expired first and keep both valid entries.
	if _, err := cache.GetOrAuthenticate(context.Background(), "agk_new1"); err != nil {
		t.Fatalf("GetOrAuthenticate(agk_new1): %v", err)
	}
	if len(cache.cache) != 3 {
		t.Fatalf("len(cache) = %d, want 3", len(cache.cache))
	}
	if _, ok := cache.cache["agk_expired"]; ok {
		t.Error("expired entry should have been swept first")
	}
	if _, ok := cache.cache["agk_soon"]; !ok {
		t.Error("valid entry agk_soon was evicted prematurely instead of expired entry")
	}

	// Now all 3 entries are valid; inserting agk_new2 evicts earliest-expiring (agk_soon).
	if _, err := cache.GetOrAuthenticate(context.Background(), "agk_new2"); err != nil {
		t.Fatalf("GetOrAuthenticate(agk_new2): %v", err)
	}
	if len(cache.cache) != 3 {
		t.Fatalf("len(cache) = %d, want 3", len(cache.cache))
	}
	if _, ok := cache.cache["agk_soon"]; ok {
		t.Error("earliest-expiring entry agk_soon should have been evicted at cap")
	}
	if _, ok := cache.cache["agk_later"]; !ok {
		t.Error("longer-lived entry agk_later should remain cached")
	}
}

func TestAgentSessionCache_BoundsNegativeCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
	}))
	defer srv.Close()

	now := time.Now()
	cache := &agentSessionCache{
		apiURL:             srv.URL,
		negTTL:             time.Hour,
		maxNegCacheEntries: 3,
		negCache: map[string]negCacheEntry{
			"agk_expired": {err: errors.New("old"), expiresAt: now.Add(-time.Minute)},
			"agk_soon":    {err: errors.New("soon"), expiresAt: now.Add(5 * time.Minute)},
			"agk_later":   {err: errors.New("later"), expiresAt: now.Add(30 * time.Minute)},
		},
	}

	// Inserting agk_bad1 sweeps agk_expired first.
	if _, err := cache.GetOrAuthenticate(context.Background(), "agk_bad1"); err == nil {
		t.Fatal("expected error for agk_bad1")
	}
	if len(cache.negCache) != 3 {
		t.Fatalf("len(negCache) = %d, want 3", len(cache.negCache))
	}
	if _, ok := cache.negCache["agk_expired"]; ok {
		t.Error("expired negative entry should have been swept first")
	}
	if _, ok := cache.negCache["agk_soon"]; !ok {
		t.Error("valid negative entry agk_soon should not have been evicted before expired entry")
	}

	// All 3 valid -> inserting agk_bad2 evicts earliest-expiring (agk_soon).
	if _, err := cache.GetOrAuthenticate(context.Background(), "agk_bad2"); err == nil {
		t.Fatal("expected error for agk_bad2")
	}
	if len(cache.negCache) != 3 {
		t.Fatalf("len(negCache) = %d, want 3", len(cache.negCache))
	}
	if _, ok := cache.negCache["agk_soon"]; ok {
		t.Error("earliest-expiring negative entry agk_soon should have been evicted at cap")
	}
	if _, ok := cache.negCache["agk_later"]; !ok {
		t.Error("longer-lived negative entry agk_later should remain cached")
	}
}

func TestServerRegistry_BoundsClientsWithLRUEviction(t *testing.T) {
	reg := &serverRegistry{
		apiURL:     "http://127.0.0.1:1",
		maxClients: 2,
	}

	c1 := reg.GetClient("agk_1")
	_ = reg.GetClient("agk_2")
	// Touch agk_1 so agk_2 becomes least-recently-used.
	if got := reg.GetClient("agk_1"); got != c1 {
		t.Fatal("expected cache hit for agk_1")
	}
	// Inserting agk_3 must evict agk_2 and keep len(cache) == 2.
	_ = reg.GetClient("agk_3")

	if len(reg.cache) != 2 {
		t.Fatalf("len(reg.cache) = %d, want 2", len(reg.cache))
	}
	if _, ok := reg.cache["agk_2"]; ok {
		t.Error("expected LRU key agk_2 to be evicted")
	}
	if reg.GetClient("agk_1") != c1 {
		t.Error("expected MRU key agk_1 to remain cached")
	}
}

// ---------------------------------------------------------------------------
// /metrics & /read-counter access control + dedicated listener
// ---------------------------------------------------------------------------

func newTestSSEConfig(t *testing.T, apiURL, metricsListen, metricsToken string) (sseMuxConfig, *agentSessionCache, *ipRateLimiter) {
	t.Helper()
	cache := &agentSessionCache{apiURL: apiURL, negTTL: time.Millisecond}
	limiter := newIPRateLimiter(10)
	t.Cleanup(limiter.Close)
	reg := &serverRegistry{apiURL: apiURL}
	rc := mcpserver.NewRESTClient(apiURL, "")
	full := mcpserver.NewServer(mcpserver.ServerConfig{RESTClient: rc, Profile: mcpserver.ProfileFull})
	core := mcpserver.NewServer(mcpserver.ServerConfig{RESTClient: rc, Profile: mcpserver.ProfileCore})
	oauth := newOAuthResources("", "")
	return sseMuxConfig{
		sessionCache:  cache,
		authLimiter:   limiter,
		srvRegistry:   reg,
		oauth:         oauth,
		fullSrv:       full,
		coreSrv:       core,
		metricsListen: metricsListen,
		metricsToken:  metricsToken,
	}, cache, limiter
}

func TestMetricsAndReadCounterAccessGate(t *testing.T) {
	cfg, _, _ := newTestSSEConfig(t, "http://127.0.0.1:1", "", "secret-metrics-token")
	cfg.fullSrv.ReadCounter.Inc("agent-1", "recall")
	mainMux, metricsMux, _ := buildSSEMuxes(cfg)
	if metricsMux != nil {
		t.Fatal("expected nil dedicated metricsMux when metricsListen is empty")
	}

	cases := []struct {
		name       string
		remoteAddr string
		headers    map[string]string
		wantCode   int
	}{
		{"loopback ipv4 without XFF", "127.0.0.1:12345", nil, http.StatusOK},
		{"loopback ipv6 without XFF", "[::1]:12345", nil, http.StatusOK},
		{"loopback with X-Forwarded-For", "127.0.0.1:12345", map[string]string{"X-Forwarded-For": "203.0.113.5"}, http.StatusForbidden},
		{"loopback with Forwarded", "127.0.0.1:12345", map[string]string{"Forwarded": "for=203.0.113.5"}, http.StatusForbidden},
		{"loopback with X-Forwarded-Host", "127.0.0.1:12345", map[string]string{"X-Forwarded-Host": "mesh.example.com"}, http.StatusForbidden},
		{"loopback with X-Forwarded-Proto", "127.0.0.1:12345", map[string]string{"X-Forwarded-Proto": "https"}, http.StatusForbidden},
		{"loopback with Via", "127.0.0.1:12345", map[string]string{"Via": "1.1 proxy"}, http.StatusForbidden},
		{"loopback with True-Client-IP", "127.0.0.1:12345", map[string]string{"True-Client-IP": "203.0.113.5"}, http.StatusForbidden},
		{"loopback with CF-Connecting-IP", "127.0.0.1:12345", map[string]string{"CF-Connecting-IP": "203.0.113.5"}, http.StatusForbidden},
		{"non-loopback without token", "192.0.2.50:12345", nil, http.StatusForbidden},
		{"non-loopback with wrong token", "192.0.2.50:12345", map[string]string{"Authorization": "Bearer wrong-token"}, http.StatusForbidden},
		{"non-loopback with valid bearer token", "192.0.2.50:12345", map[string]string{"Authorization": "Bearer secret-metrics-token"}, http.StatusOK},
		{"loopback with XFF and valid bearer token", "127.0.0.1:12345", map[string]string{"X-Forwarded-For": "203.0.113.5", "Authorization": "Bearer secret-metrics-token"}, http.StatusOK},
	}

	for _, path := range []string{"/metrics", "/read-counter"} {
		for _, tc := range cases {
			t.Run(path+" "+tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.RemoteAddr = tc.remoteAddr
				for k, v := range tc.headers {
					req.Header.Set(k, v)
				}
				rec := httptest.NewRecorder()
				mainMux.ServeHTTP(rec, req)
				if rec.Code != tc.wantCode {
					t.Errorf("%s (%s): status = %d, want %d (body=%q)", path, tc.name, rec.Code, tc.wantCode, rec.Body.String())
				}
			})
		}
	}
}

func TestDedicatedMetricsListen_UnmountsFromMainMux(t *testing.T) {
	cfg, _, _ := newTestSSEConfig(t, "http://127.0.0.1:1", "127.0.0.1:9105", "")
	mainMux, metricsMux, _ := buildSSEMuxes(cfg)
	if metricsMux == nil {
		t.Fatal("expected non-nil dedicated metricsMux")
	}

	for _, path := range []string{"/metrics", "/read-counter"} {
		// Main mux must not expose metrics or read-counter at all (404).
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		mainMux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("main mux %s: got status %d, want 404", path, rec.Code)
		}

		// Dedicated metrics mux serves them on 200.
		mRec := httptest.NewRecorder()
		metricsMux.ServeHTTP(mRec, httptest.NewRequest(http.MethodGet, path, nil))
		if mRec.Code != http.StatusOK {
			t.Errorf("dedicated metrics mux %s: got status %d, want 200", path, mRec.Code)
		}
	}

	// Dedicated metrics mux also enforces MESH_MCP_METRICS_TOKEN if configured.
	cfgTok, _, _ := newTestSSEConfig(t, "http://127.0.0.1:1", "127.0.0.1:9105", "tok-123")
	_, tokMetricsMux, _ := buildSSEMuxes(cfgTok)
	recNoAuth := httptest.NewRecorder()
	tokMetricsMux.ServeHTTP(recNoAuth, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if recNoAuth.Code != http.StatusForbidden {
		t.Errorf("dedicated metrics mux without token: got %d, want 403", recNoAuth.Code)
	}
	reqAuth := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	reqAuth.Header.Set("Authorization", "Bearer tok-123")
	recAuth := httptest.NewRecorder()
	tokMetricsMux.ServeHTTP(recAuth, reqAuth)
	if recAuth.Code != http.StatusOK {
		t.Errorf("dedicated metrics mux with valid token: got %d, want 200", recAuth.Code)
	}
}

// ---------------------------------------------------------------------------
// Sanitized 403 error responses
// ---------------------------------------------------------------------------

func TestAuth403Responses_DoNotLeakInternalErrors(t *testing.T) {
	const leakedDetail = "internal-upstream-secret-host:5432-connection-refused"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, leakedDetail, http.StatusUnauthorized)
	}))
	defer api.Close()

	cfg, _, _ := newTestSSEConfig(t, api.URL, "", "")
	mainMux, _, _ := buildSSEMuxes(cfg)

	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/sse"},
		{http.MethodGet, "/core/sse"},
		{http.MethodPost, "/mcp"},
		{http.MethodPost, "/core"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
			req.Header.Set("X-Agent-Key", fmt.Sprintf("agk_bad_%s", strings.TrimPrefix(tc.path, "/")))
			rec := httptest.NewRecorder()
			mainMux.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s: got status %d, want 403", tc.path, rec.Code)
			}
			body := rec.Body.String()
			if strings.Contains(body, leakedDetail) || strings.Contains(body, "401") {
				t.Errorf("%s leaked internal error details in 403 body: %q", tc.path, body)
			}
			if strings.TrimSpace(body) != "Authentication failed" {
				t.Errorf("%s: 403 body = %q, want %q", tc.path, body, "Authentication failed\n")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Server timeouts, graceful shutdown & read-counter file behavior
// ---------------------------------------------------------------------------

func TestHTTPServerTimeouts(t *testing.T) {
	mainSrv := newMainHTTPServer("127.0.0.1:0", http.NewServeMux())
	if mainSrv.ReadHeaderTimeout != 10*time.Second {
		t.Errorf("main ReadHeaderTimeout = %v, want 10s", mainSrv.ReadHeaderTimeout)
	}
	if mainSrv.IdleTimeout != 120*time.Second {
		t.Errorf("main IdleTimeout = %v, want 120s", mainSrv.IdleTimeout)
	}
	if mainSrv.MaxHeaderBytes != 1<<20 {
		t.Errorf("main MaxHeaderBytes = %d, want %d", mainSrv.MaxHeaderBytes, 1<<20)
	}
	if mainSrv.WriteTimeout != 0 {
		t.Errorf("main WriteTimeout = %v, want 0 so active /sse streams are not severed", mainSrv.WriteTimeout)
	}

	metricsSrv := newMetricsHTTPServer("127.0.0.1:0", http.NewServeMux())
	if metricsSrv.ReadHeaderTimeout != 10*time.Second {
		t.Errorf("metrics ReadHeaderTimeout = %v, want 10s", metricsSrv.ReadHeaderTimeout)
	}
	if metricsSrv.WriteTimeout != 30*time.Second {
		t.Errorf("metrics WriteTimeout = %v, want 30s", metricsSrv.WriteTimeout)
	}
	if metricsSrv.IdleTimeout != 60*time.Second {
		t.Errorf("metrics IdleTimeout = %v, want 60s", metricsSrv.IdleTimeout)
	}
}

func TestReadCounterFilePath_NoOpenClawDefault(t *testing.T) {
	t.Setenv("MESH_MCP_COUNTER_FILE", "")
	if got := readCounterFilePath(); got != "" {
		t.Errorf("unset MESH_MCP_COUNTER_FILE returned %q, want empty string", got)
	}

	t.Setenv("MESH_MCP_COUNTER_FILE", "   ")
	if got := readCounterFilePath(); got != "" {
		t.Errorf("whitespace MESH_MCP_COUNTER_FILE returned %q, want empty string", got)
	}

	t.Setenv("MESH_MCP_COUNTER_FILE", " /tmp/custom-counter.json ")
	if got := readCounterFilePath(); got != "/tmp/custom-counter.json" {
		t.Errorf("MESH_MCP_COUNTER_FILE returned %q, want /tmp/custom-counter.json", got)
	}
}

func TestResolveMetricsToken(t *testing.T) {
	clearAll := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"MESH_MCP_METRICS_TOKEN",
			"MESH_MCP_METRICS_TOKEN_FILE",
			"MESH_METRICS_TOKEN",
			"MESH_METRICS_TOKEN_FILE",
		} {
			t.Setenv(k, "")
		}
	}

	t.Run("unset returns empty without error", func(t *testing.T) {
		clearAll(t)
		tok, err := resolveMetricsToken()
		if err != nil || tok != "" {
			t.Fatalf("got (%q, %v), want (\"\", nil)", tok, err)
		}
	})

	t.Run("MESH_MCP_METRICS_TOKEN wins over fallbacks", func(t *testing.T) {
		clearAll(t)
		t.Setenv("MESH_MCP_METRICS_TOKEN", " primary ")
		t.Setenv("MESH_METRICS_TOKEN", "fallback")
		tok, err := resolveMetricsToken()
		if err != nil || tok != "primary" {
			t.Fatalf("got (%q, %v), want (\"primary\", nil)", tok, err)
		}
	})

	t.Run("MESH_MCP_METRICS_TOKEN_FILE single line trimmed", func(t *testing.T) {
		clearAll(t)
		p := filepath.Join(t.TempDir(), "tok")
		if err := os.WriteFile(p, []byte("  file-token-123 \n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MESH_MCP_METRICS_TOKEN_FILE", p)
		tok, err := resolveMetricsToken()
		if err != nil || tok != "file-token-123" {
			t.Fatalf("got (%q, %v), want (\"file-token-123\", nil)", tok, err)
		}
	})

	t.Run("MESH_METRICS_TOKEN and MESH_METRICS_TOKEN_FILE fallbacks work", func(t *testing.T) {
		clearAll(t)
		t.Setenv("MESH_METRICS_TOKEN", " compose-tok ")
		tok, err := resolveMetricsToken()
		if err != nil || tok != "compose-tok" {
			t.Fatalf("MESH_METRICS_TOKEN got (%q, %v)", tok, err)
		}

		clearAll(t)
		p := filepath.Join(t.TempDir(), "compose_tok")
		if err := os.WriteFile(p, []byte("compose-file-tok\r\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MESH_METRICS_TOKEN_FILE", p)
		tok, err = resolveMetricsToken()
		if err != nil || tok != "compose-file-tok" {
			t.Fatalf("MESH_METRICS_TOKEN_FILE got (%q, %v)", tok, err)
		}
	})

	t.Run("missing empty or multiline token file fails closed", func(t *testing.T) {
		clearAll(t)
		t.Setenv("MESH_METRICS_TOKEN_FILE", filepath.Join(t.TempDir(), "missing"))
		if _, err := resolveMetricsToken(); err == nil {
			t.Error("expected error for missing token file")
		}

		emptyPath := filepath.Join(t.TempDir(), "empty")
		_ = os.WriteFile(emptyPath, []byte("  \n"), 0o600)
		t.Setenv("MESH_METRICS_TOKEN_FILE", emptyPath)
		if _, err := resolveMetricsToken(); err == nil {
			t.Error("expected error for empty token file")
		}

		multiPath := filepath.Join(t.TempDir(), "multi")
		_ = os.WriteFile(multiPath, []byte("tok1\ntok2\n"), 0o600)
		t.Setenv("MESH_METRICS_TOKEN_FILE", multiPath)
		if _, err := resolveMetricsToken(); err == nil {
			t.Error("expected error for multiline token file")
		}
	})
}

func TestRunSSEServers_GracefulShutdownAndFinalFlush(t *testing.T) {
	counterPath := filepath.Join(t.TempDir(), "counter.json")
	cfg, cache, limiter := newTestSSEConfig(t, "http://127.0.0.1:1", "127.0.0.1:0", "")
	cfg.fullSrv.ReadCounter.Inc("agent-1", "recall")
	mainMux, metricsMux, closeSSE := buildSSEMuxes(cfg)

	mainLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metricsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	mainSrv := newMainHTTPServer(mainLn.Addr().String(), mainMux)
	metricsSrv := newMetricsHTTPServer(metricsLn.Addr().String(), metricsMux)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runSSEServers(ctx, sseRunConfig{
			httpServer:      mainSrv,
			mainListener:    mainLn,
			metricsServer:   metricsSrv,
			metricsLn:       metricsLn,
			closeSSE:        closeSSE,
			authLimiter:     limiter,
			sessionCache:    cache,
			readCounter:     cfg.fullSrv.ReadCounter,
			counterFile:     counterPath,
			flushInterval:   time.Hour,
			shutdownTimeout: 2 * time.Second,
		})
	}()

	// Verify dedicated metrics server is live before shutdown.
	resp, err := http.Get("http://" + metricsLn.Addr().String() + "/read-counter")
	if err != nil {
		t.Fatalf("GET /read-counter: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"recall":1`) {
		t.Fatalf("unexpected /read-counter response: %d %s", resp.StatusCode, body)
	}

	// Cancel context to trigger graceful shutdown.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSSEServers returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runSSEServers did not shut down cleanly in time")
	}

	// Verify final flush wrote the counter snapshot.
	data, err := os.ReadFile(counterPath)
	if err != nil {
		t.Fatalf("expected final flush file at %s: %v", counterPath, err)
	}
	if !strings.Contains(string(data), `"recall": 1`) {
		t.Errorf("final flushed counter missing recall=1: %s", data)
	}

	// Verify authLimiter.Close() ran.
	select {
	case <-limiter.stopCh:
	default:
		t.Error("expected authLimiter stopCh to be closed on shutdown")
	}
}

func TestRunSSEServers_ActiveSSEStreamClosesQuicklyOnShutdown(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agents/me" || r.Header.Get("X-Agent-Key") != "agk_good" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":           "11111111-1111-1111-1111-111111111111",
			"workspace_id": "22222222-2222-2222-2222-222222222222",
			"name":         "sse-probe",
			"agent_type":   "agent",
		})
	}))
	defer api.Close()

	counterPath := filepath.Join(t.TempDir(), "counter-sse.json")
	cfg, cache, limiter := newTestSSEConfig(t, api.URL, "", "")
	cfg.fullSrv.ReadCounter.Inc("agent-sse", "get_context")
	mainMux, _, closeSSE := buildSSEMuxes(cfg)

	mainLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mainSrv := newMainHTTPServer(mainLn.Addr().String(), mainMux)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runSSEServers(ctx, sseRunConfig{
			httpServer:      mainSrv,
			mainListener:    mainLn,
			closeSSE:        closeSSE,
			authLimiter:     limiter,
			sessionCache:    cache,
			readCounter:     cfg.fullSrv.ReadCounter,
			counterFile:     counterPath,
			flushInterval:   time.Hour,
			shutdownTimeout: 15 * time.Second,
		})
	}()

	// Open a live /sse stream and hold the client connection open.
	req, err := http.NewRequest(http.MethodGet, "http://"+mainLn.Addr().String()+"/sse", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Agent-Key", "agk_good")
	sseResp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("GET /sse: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sse status = %d, want 200", sseResp.StatusCode)
	}

	// Wait until the initial endpoint event is flushed so the SSE handler is inside its stream loop.
	reader := bufio.NewReader(sseResp.Body)
	line, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(line, "event: endpoint") {
		t.Fatalf("expected SSE endpoint event, got %q (err=%v)", line, err)
	}

	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSSEServers returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("shutdown stalled with active /sse client (>2s, expected immediate session close)")
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Errorf("shutdown took %v, expected < 2s", elapsed)
	}

	data, err := os.ReadFile(counterPath)
	if err != nil {
		t.Fatalf("expected final flush file after SSE shutdown: %v", err)
	}
	if !strings.Contains(string(data), `"get_context": 1`) {
		t.Errorf("final flushed counter missing get_context=1: %s", data)
	}
}
