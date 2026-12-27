package main

import (
	"container/list"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	mcpserver "github.com/entire-vc/evc-mesh-mcp/internal/mcp"

	sdkserver "github.com/mark3labs/mcp-go/server"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// authRetryAttempts is the number of GetAgentMe attempts on startup before
// giving up. authRetryBackoff is the delay before the first retry, doubling
// each subsequent attempt (1s, 2s for 3 attempts). authRetryBackoff is a
// var, not a const, so tests can shrink it instead of eating the real delay.
const authRetryAttempts = 3

var authRetryBackoff = time.Second

// authenticateWithRetry calls GetAgentMe, retrying only on transient
// failures (gateway 502/503/504, or a network error before any response
// came back). A one-shot 502 from the Mesh API gateway used to be
// indistinguishable from a bad credential: log.Fatalf killed the process
// before a single MCP tool was registered, leaving the whole session
// without Mesh tools until a manual restart. A 401/403/404
// is a real auth/config problem and returns immediately — retrying those
// would just mask the failure behind a few seconds of pointless waiting.
func authenticateWithRetry(ctx context.Context, restClient *mcpserver.RESTClient) (map[string]any, error) {
	backoff := authRetryBackoff

	var lastErr error
	for attempt := 1; attempt <= authRetryAttempts; attempt++ {
		agentInfo, err := restClient.GetAgentMe(ctx)
		if err == nil {
			return agentInfo, nil
		}
		lastErr = err

		if !isTransientAuthError(err) || attempt == authRetryAttempts {
			return nil, err
		}

		log.Printf("Agent authentication attempt %d/%d failed (%v), retrying in %s...", attempt, authRetryAttempts, err, backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		backoff *= 2
	}
	return nil, lastErr
}

// isTransientAuthError reports whether err is worth retrying: a 502/503/504
// from the gateway, or a network-level error that happened before the
// server ever responded (connection refused/reset, DNS failure, timeout —
// none of these come back as an *mcpserver.APIError, since that type only
// wraps a response the server actually sent). Any other APIError status
// (401/403/404/...) is a real, non-transient failure and must not be
// retried.
func isTransientAuthError(err error) bool {
	var apiErr *mcpserver.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	return true
}

// isCredentialRejection reports whether err means the Mesh API looked at the
// credential and refused it: any 4xx it answered with, except 408/429, which
// say "try again later", not "this credential is bad". A 5xx, a network error
// or an unusable response is not a verdict on the credential at all, and must
// neither be remembered against it nor turned into a "your token is invalid"
// answer that sends an OAuth client off to re-authorize.
func isCredentialRejection(err error) bool {
	var apiErr *mcpserver.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	code := apiErr.StatusCode
	return code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
}

// unconfiguredHint is returned by every tool call when stdio mode starts
// without an agent key or a chat token file.
const unconfiguredHint = "EVC Mesh is not configured yet. Set MESH_API_URL to your Mesh instance " +
	"(for example https://mesh.example.com) and MESH_AGENT_KEY to an agent key (agk_...) " +
	"created in that workspace under Settings → Agents, or MESH_CHAT_TOKEN_FILE to a file " +
	"holding a chat-session token (cst_...), then restart the MCP server."

func main() {
	// All logging goes to stderr so that stdout is reserved for MCP JSON-RPC.
	log.SetOutput(os.Stderr)

	// Parse CLI flags.
	transportFlag := flag.String("transport", "", "Transport mode: stdio or sse (overrides MESH_MCP_TRANSPORT)")
	versionFlag := flag.Bool("version", false, "Print the build git SHA and exit")
	flag.Parse()

	// Print version and exit before anything that requires network/env setup
	// (MESH_AGENT_KEY, API connectivity) — origin of the installed binary must
	// be checkable offline.
	if *versionFlag {
		fmt.Println(mcpserver.BuildSHA)
		return
	}

	// 1. Determine transport mode from flag or env var.
	transport := "stdio"
	if envTransport := os.Getenv("MESH_MCP_TRANSPORT"); envTransport != "" {
		transport = strings.ToLower(envTransport)
	}
	if *transportFlag != "" {
		transport = strings.ToLower(*transportFlag)
	}
	if transport != "stdio" && transport != "sse" {
		log.Fatalf("Invalid transport %q: must be 'stdio' or 'sse'", transport)
	}

	// 2. Get REST API base URL.
	apiURL := os.Getenv("MESH_API_URL")
	if apiURL == "" {
		apiURL = "http://localhost:8005"
	}

	// 3. For stdio mode, MESH_AGENT_KEY identifies the agent. Without it the
	//    server still starts, in unconfigured mode: it initializes and lists
	//    its tools, and every tool call returns setup instructions. That is
	//    what MCP clients and catalogs need to inspect the server before the
	//    user has entered credentials.
	//    MESH_CHAT_TOKEN_FILE replaces the agent key for a chat host: the bearer
	//    is the chat-session token in that file, and MESH_AGENT_KEY, if also
	//    set, is ignored.
	//    For SSE mode, agent keys are provided per-connection via HTTP headers/query params.
	agentKey := os.Getenv("MESH_AGENT_KEY")
	chatTokenFile := strings.TrimSpace(os.Getenv(mcpserver.ChatTokenFileEnv))

	// Tool profile for stdio mode (SSE serves both profiles on separate paths).
	profile := strings.ToLower(strings.TrimSpace(os.Getenv("MESH_MCP_PROFILE")))
	if profile == "" {
		profile = mcpserver.ProfileFull
	}
	if transport == "stdio" && profile != mcpserver.ProfileCore && profile != mcpserver.ProfileFull {
		log.Fatalf("Invalid MESH_MCP_PROFILE %q: must be 'core' or 'full'", profile)
	}

	// 4. Start transport.
	switch transport {
	case "stdio":
		if agentKey == "" && chatTokenFile == "" {
			log.Println("Neither MESH_AGENT_KEY nor MESH_CHAT_TOKEN_FILE is set — starting unconfigured: tools are listed, calls return setup instructions")
			srv := mcpserver.NewServer(mcpserver.ServerConfig{
				Profile:   profile,
				SetupHint: unconfiguredHint,
			})
			if err := sdkserver.ServeStdio(srv.MCPServer()); err != nil {
				log.Fatalf("MCP server error: %v", err)
			}
			return
		}
		restClient := mcpserver.NewRESTClientFromEnv(apiURL)
		if restClient.UsesChatToken() {
			log.Printf("Authenticating with the chat token from %s", mcpserver.ChatTokenFileEnv)
		}

		// Verify connectivity and get agent info.
		log.Printf("Connecting to Mesh API at %s...", apiURL)
		agentInfo, err := authenticateWithRetry(context.Background(), restClient)
		if err != nil {
			// Keep serving instead of exiting: the client still sees the tools,
			// and every call retries authentication and, until it succeeds,
			// returns the reason. A transient API outage at startup used to
			// leave the client with no Mesh tools for the whole session.
			log.Printf("Agent authentication failed: %v — serving tools, will retry on each call", err)
			srv := mcpserver.NewServer(mcpserver.ServerConfig{
				RESTClient: restClient,
				Profile:    profile,
				LocalFiles: true,
				// One stdio process serves one client session.
				SessionReadCache: true,
				Authenticate: func(ctx context.Context) (*mcpserver.AgentSession, error) {
					info, err := restClient.GetAgentMe(ctx)
					if err != nil {
						return nil, err
					}
					id, _ := info["id"].(string)
					ws, _ := info["workspace_id"].(string)
					name, _ := info["name"].(string)
					typ, _ := info["agent_type"].(string)
					return buildSession(id, ws, name, typ)
				},
			})
			if err := sdkserver.ServeStdio(srv.MCPServer()); err != nil {
				log.Fatalf("MCP server error: %v", err)
			}
			return
		}

		agentID, _ := agentInfo["id"].(string)
		agentName, _ := agentInfo["name"].(string)
		agentType, _ := agentInfo["agent_type"].(string)
		workspaceID, _ := agentInfo["workspace_id"].(string)

		log.Printf("Authenticated as agent: %s (ID: %s, type: %s)", agentName, agentID, agentType)

		// Parse UUIDs.
		session, err := buildSession(agentID, workspaceID, agentName, agentType)
		if err != nil {
			log.Fatalf("Invalid agent data from API: %v", err)
		}

		cfg := mcpserver.ServerConfig{
			Session:    session,
			RESTClient: restClient,
			Profile:    profile,
			LocalFiles: true,
			// One stdio process serves one client session.
			SessionReadCache:       true,
			SharedResultCapability: os.Getenv("MESH_MCP_SHARED_RESULT_CAPABILITY") == "1",
			SharedResultExposure:   os.Getenv("MESH_MCP_SHARED_RESULT_EXPOSURE") == "1",
		}

		srv := mcpserver.NewServer(cfg)
		log.Println("Starting MCP server on stdio transport...")
		if err := sdkserver.ServeStdio(srv.MCPServer()); err != nil {
			log.Fatalf("MCP server error: %v", err)
		}

	case "sse":
		publicURL := strings.TrimSpace(os.Getenv("MESH_MCP_PUBLIC_URL"))
		trusted := parseTrustedProxies(os.Getenv("MESH_MCP_TRUSTED_PROXIES"))

		sessionCache := newAgentSessionCache(apiURL, publicURL)
		defer sessionCache.Close()

		oauth := newOAuthResourcesWithTrustedProxies(publicURL, os.Getenv("MESH_MCP_OAUTH_ISSUER"), trusted)
		oauth.warnIfMisconfigured()

		authLimiter := newIPRateLimiterWithTrustedProxies(envIntOrDefault("MESH_MCP_AUTH_FAIL_RPM", defaultAuthFailRPM), trusted)
		defer authLimiter.Close()

		srvRegistry := &serverRegistry{
			apiURL:    apiURL,
			publicURL: publicURL,
		}

		sharedRestClient := mcpserver.NewRESTClient(apiURL, "")
		sharedRestClient.SetForwardedOrigin(publicURL)

		fullSrv := mcpserver.NewServer(mcpserver.ServerConfig{
			RESTClient: sharedRestClient,
			Profile:    mcpserver.ProfileFull,
		})
		coreSrv := mcpserver.NewServer(mcpserver.ServerConfig{
			RESTClient: sharedRestClient,
			Profile:    mcpserver.ProfileCore,
		})

		host := os.Getenv("MESH_MCP_HOST")
		if host == "" {
			host = "0.0.0.0"
		}
		port := os.Getenv("MESH_MCP_PORT")
		if port == "" {
			port = "8081"
		}
		addr := host + ":" + port

		metricsListen := strings.TrimSpace(os.Getenv("MESH_MCP_METRICS_LISTEN"))
		metricsToken, err := resolveMetricsToken()
		if err != nil {
			log.Fatalf("Metrics configuration error: %v", err)
		}
		counterFile := readCounterFilePath()

		mux, metricsMux, closeSSE := buildSSEMuxes(sseMuxConfig{
			publicURL:     publicURL,
			sessionCache:  sessionCache,
			authLimiter:   authLimiter,
			srvRegistry:   srvRegistry,
			oauth:         oauth,
			fullSrv:       fullSrv,
			coreSrv:       coreSrv,
			metricsListen: metricsListen,
			metricsToken:  metricsToken,
		})

		log.Printf("Starting MCP SSE server on %s (multi-agent mode)", addr)
		log.Printf("  Full profile SSE endpoint: %s/sse", dialableURL(publicURL, host, port))
		log.Printf("  Core profile SSE endpoint: %s%s/sse", dialableURL(publicURL, host, port), coreBasePath)
		log.Printf("  Full profile streamable HTTP: %s%s", dialableURL(publicURL, host, port), streamablePath)
		log.Printf("  Core profile streamable HTTP: %s%s", dialableURL(publicURL, host, port), coreBasePath)
		if publicURL == "" {
			log.Printf("  Message endpoint is advertised relative to the URL each client connects to.")
			log.Printf("  Set MESH_MCP_PUBLIC_URL if your clients require an absolute endpoint URL.")
		} else {
			log.Printf("  Message endpoint is advertised under MESH_MCP_PUBLIC_URL=%s", publicURL)
		}
		if metricsMux != nil {
			log.Printf("  Read counter:     http://%s/read-counter (dedicated metrics listener)", metricsListen)
			log.Printf("  Metrics:          http://%s/metrics (dedicated metrics listener)", metricsListen)
		} else {
			log.Printf("  Read counter:     %s/read-counter", dialableURL(publicURL, host, port))
			log.Printf("  Metrics:          %s/metrics", dialableURL(publicURL, host, port))
		}
		if counterFile != "" {
			log.Printf("  Counter file:     %s", counterFile)
		} else {
			log.Printf("  Counter file:     disabled (MESH_MCP_COUNTER_FILE unset)")
		}
		log.Printf("  Auth: Authorization: Bearer <OAuth access token (mot_...) or agk_ key>, X-Agent-Key, or ?agent_key=agk_... (SSE connect only)")
		log.Printf("  OAuth resource metadata: %s%s", dialableURL(publicURL, host, port), protectedResourceWellKnown)

		mainLn, err := net.Listen("tcp", addr)
		if err != nil {
			log.Fatalf("MCP SSE listen error on %s: %v", addr, err)
		}

		var metricsLn net.Listener
		var metricsServer *http.Server
		if metricsMux != nil {
			metricsLn, err = net.Listen("tcp", metricsListen)
			if err != nil {
				_ = mainLn.Close()
				log.Fatalf("Metrics listen error on %s: %v", metricsListen, err)
			}
			metricsServer = newMetricsHTTPServer(metricsListen, metricsMux)
		}

		httpServer := newMainHTTPServer(addr, mux)

		sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stopSignals()

		if err := runSSEServers(sigCtx, sseRunConfig{
			httpServer:    httpServer,
			mainListener:  mainLn,
			metricsServer: metricsServer,
			metricsLn:     metricsLn,
			closeSSE:      closeSSE,
			authLimiter:   authLimiter,
			sessionCache:  sessionCache,
			readCounter:   fullSrv.ReadCounter,
			counterFile:   counterFile,
		}); err != nil {
			log.Fatalf("MCP SSE server error: %v", err)
		}
	}
}

type sseMuxConfig struct {
	publicURL     string
	sessionCache  *agentSessionCache
	authLimiter   *ipRateLimiter
	srvRegistry   *serverRegistry
	oauth         *oauthResources
	fullSrv       *mcpserver.Server
	coreSrv       *mcpserver.Server
	metricsListen string
	metricsToken  string
}

func buildSSEMuxes(cfg sseMuxConfig) (mainMux *http.ServeMux, metricsMux *http.ServeMux, closeSSE func()) {
	sseContextFunc := func(ctx context.Context, r *http.Request) context.Context {
		key := extractAgentKeyFromRequest(r)
		if key == "" {
			log.Printf("SSE request without agent key from %s", r.RemoteAddr)
			return ctx
		}

		session, err := cfg.sessionCache.GetOrAuthenticate(ctx, key)
		if err != nil {
			log.Printf("SSE auth failed for key %s...: %v", safeKeyPrefix(key), err)
			return ctx
		}

		perAgentClient := cfg.srvRegistry.GetClient(key)
		ctx = mcpserver.ContextWithSession(ctx, session)
		ctx = mcpserver.ContextWithRESTClient(ctx, perAgentClient)
		return ctx
	}

	sseOpts := func(basePath string) []sdkserver.SSEOption {
		opts := []sdkserver.SSEOption{
			sdkserver.WithKeepAlive(true),
			sdkserver.WithSSEContextFunc(sseContextFunc),
		}
		return append(opts, advertiseOptions(cfg.publicURL, basePath)...)
	}

	fullSSE := sdkserver.NewSSEServer(cfg.fullSrv.MCPServer(), sseOpts("")...)
	coreSSE := sdkserver.NewSSEServer(cfg.coreSrv.MCPServer(), sseOpts(coreBasePath)...)

	mux := http.NewServeMux()

	mux.Handle("/sse", sseConnectHandler(cfg.sessionCache, cfg.authLimiter, "SSE connection", fullSSE.SSEHandler()))
	mux.Handle("/message", fullSSE.MessageHandler())

	mux.Handle(coreBasePath+"/sse", sseConnectHandler(cfg.sessionCache, cfg.authLimiter, "SSE core connection", coreSSE.SSEHandler()))
	mux.Handle(coreBasePath+"/message", coreSSE.MessageHandler())

	streamOpts := []sdkserver.StreamableHTTPOption{
		sdkserver.WithStateLess(true),
		sdkserver.WithHTTPContextFunc(func(ctx context.Context, r *http.Request) context.Context {
			return mcpserver.ContextWithRESTClient(ctx, cfg.srvRegistry.GetClient(extractAgentKeyFromRequest(r)))
		}),
	}
	fullHTTP := sdkserver.NewStreamableHTTPServer(cfg.fullSrv.MCPServer(), streamOpts...)
	coreHTTP := sdkserver.NewStreamableHTTPServer(cfg.coreSrv.MCPServer(), streamOpts...)
	mux.Handle(streamablePath, requireCredential(cfg.sessionCache, cfg.authLimiter, "streamable", cfg.oauth, profileFull, mcpserver.WithHTTPTaskReadSessions(fullHTTP)))
	mux.Handle(coreBasePath, requireCredential(cfg.sessionCache, cfg.authLimiter, "streamable core", cfg.oauth, profileCore, mcpserver.WithHTTPTaskReadSessions(coreHTTP)))

	mux.Handle(protectedResourceWellKnown, cfg.oauth.handler())
	mux.Handle(protectedResourceWellKnown+"/", cfg.oauth.handler())

	rcHandler := readCounterHandler(cfg.fullSrv.ReadCounter)
	promHandler := promhttp.Handler()

	if cfg.metricsListen != "" {
		metricsMux = http.NewServeMux()
		metricsMux.Handle("/read-counter", dedicatedMetricsGate(cfg.metricsToken, rcHandler))
		metricsMux.Handle("/metrics", dedicatedMetricsGate(cfg.metricsToken, promHandler))
	} else {
		mux.Handle("/read-counter", metricsGate(cfg.metricsToken, rcHandler))
		mux.Handle("/metrics", metricsGate(cfg.metricsToken, promHandler))
	}

	closeSSE = func() {
		fullSSE.CloseSessions()
		coreSSE.CloseSessions()
	}

	return mux, metricsMux, closeSSE
}

func sseConnectHandler(cache *agentSessionCache, limiter *ipRateLimiter, what string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := extractAgentKeyFromRequest(r)
		if key == "" {
			http.Error(w, "Missing agent key: provide Authorization: Bearer <OAuth access token or agk_ key>, X-Agent-Key header, or ?agent_key query param", http.StatusUnauthorized)
			return
		}
		if refuseOAuthOnSSE(w, key) {
			return
		}
		if !cache.peekValid(key) && !checkAuthRateLimit(w, r, limiter) {
			return
		}

		if _, err := cache.GetOrAuthenticate(r.Context(), key); err != nil {
			log.Printf("%s auth failed for key %s...: %v", what, safeKeyPrefix(key), err)
			http.Error(w, "Authentication failed", http.StatusForbidden)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func readCounterHandler(rc *mcpserver.ReadCounter) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		snap := rc.Snapshot()
		data, err := json.Marshal(snap)
		if err != nil {
			http.Error(w, "marshal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
}

func bearerTokenMatches(r *http.Request, token string) bool {
	if token == "" {
		return false
	}
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(auth) <= len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return false
	}
	got := strings.TrimSpace(auth[len(prefix):])
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}

func isLoopbackRemoteAddr(remoteAddr string) bool {
	ip, _ := parseRemoteAddrIP(remoteAddr)
	return ip.IsValid() && ip.IsLoopback()
}

var forwardedHeaderNames = []string{
	"X-Forwarded-For",
	"Forwarded",
	"X-Real-Ip",
	"X-Forwarded-Host",
	"X-Forwarded-Proto",
	"Via",
	"True-Client-IP",
	"CF-Connecting-IP",
}

func hasForwardedHeaders(r *http.Request) bool {
	for _, name := range forwardedHeaderNames {
		if len(r.Header.Values(name)) > 0 {
			return true
		}
	}
	return false
}

func resolveMetricsToken() (string, error) {
	if tok := strings.TrimSpace(os.Getenv("MESH_MCP_METRICS_TOKEN")); tok != "" {
		return tok, nil
	}
	if path := strings.TrimSpace(os.Getenv("MESH_MCP_METRICS_TOKEN_FILE")); path != "" {
		return readSingleLineTokenFile("MESH_MCP_METRICS_TOKEN_FILE", path)
	}
	if tok := strings.TrimSpace(os.Getenv("MESH_METRICS_TOKEN")); tok != "" {
		return tok, nil
	}
	if path := strings.TrimSpace(os.Getenv("MESH_METRICS_TOKEN_FILE")); path != "" {
		return readSingleLineTokenFile("MESH_METRICS_TOKEN_FILE", path)
	}
	return "", nil
}

func readSingleLineTokenFile(envName, path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to read %s (%s): %w", envName, path, err)
	}
	tok := strings.TrimSpace(string(data))
	if tok == "" {
		return "", fmt.Errorf("%s (%s) is empty", envName, path)
	}
	if strings.ContainsAny(tok, "\r\n") {
		return "", fmt.Errorf("%s (%s) must contain a single line", envName, path)
	}
	return tok, nil
}

func metricsAccessAllowed(r *http.Request, token string) bool {
	if bearerTokenMatches(r, token) {
		return true
	}
	return isLoopbackRemoteAddr(r.RemoteAddr) && !hasForwardedHeaders(r)
}

func metricsGate(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !metricsAccessAllowed(r, token) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func dedicatedMetricsGate(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !bearerTokenMatches(r, token) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func newMainHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
		// WriteTimeout is intentionally NOT set on the SSE server because /sse
		// keeps long-lived streaming connections open; Go's WriteTimeout spans
		// from the end of request header read to the end of the response write
		// and would forcibly sever active SSE streams.
	}
}

func newMetricsHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}

type sseRunConfig struct {
	httpServer      *http.Server
	mainListener    net.Listener
	metricsServer   *http.Server
	metricsLn       net.Listener
	closeSSE        func()
	authLimiter     *ipRateLimiter
	sessionCache    *agentSessionCache
	readCounter     *mcpserver.ReadCounter
	counterFile     string
	flushInterval   time.Duration
	shutdownTimeout time.Duration
}

func runSSEServers(ctx context.Context, cfg sseRunConfig) error {
	flushInterval := cfg.flushInterval
	if flushInterval <= 0 {
		flushInterval = 5 * time.Minute
	}
	shutdownTimeout := cfg.shutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = 15 * time.Second
	}

	if cfg.closeSSE != nil {
		cfg.httpServer.RegisterOnShutdown(cfg.closeSSE)
	}

	flushCtx, stopFlush := context.WithCancel(ctx)
	defer stopFlush()

	var flushDone chan struct{}
	if cfg.counterFile != "" && cfg.readCounter != nil {
		flushDone = make(chan struct{})
		go func() {
			defer close(flushDone)
			ticker := time.NewTicker(flushInterval)
			defer ticker.Stop()
			for {
				select {
				case <-flushCtx.Done():
					return
				case <-ticker.C:
					if err := cfg.readCounter.WriteFile(cfg.counterFile); err != nil {
						log.Printf("read-counter flush error: %v", err)
					}
				}
			}
		}()
	}

	errCh := make(chan error, 2)
	go func() {
		err := cfg.httpServer.Serve(cfg.mainListener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	if cfg.metricsServer != nil && cfg.metricsLn != nil {
		go func() {
			err := cfg.metricsServer.Serve(cfg.metricsLn)
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	var serveErr error
	select {
	case <-ctx.Done():
		log.Println("Shutdown signal received, stopping MCP HTTP servers...")
	case serveErr = <-errCh:
	}

	stopFlush()
	if cfg.closeSSE != nil {
		cfg.closeSSE()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := cfg.httpServer.Shutdown(shutdownCtx); err != nil {
			log.Printf("HTTP server shutdown error: %v", err)
			_ = cfg.httpServer.Close()
		}
	}()
	if cfg.metricsServer != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := cfg.metricsServer.Shutdown(shutdownCtx); err != nil {
				log.Printf("Metrics server shutdown error: %v", err)
				_ = cfg.metricsServer.Close()
			}
		}()
	}
	wg.Wait()

	if flushDone != nil {
		<-flushDone
	}
	if cfg.counterFile != "" && cfg.readCounter != nil {
		if err := cfg.readCounter.WriteFile(cfg.counterFile); err != nil {
			log.Printf("final read-counter flush error: %v", err)
		}
	}
	cfg.authLimiter.Close()
	cfg.sessionCache.Close()

	return serveErr
}

// coreBasePath is the path prefix the lightweight (core-profile) SSE endpoints
// are mounted at. It has to be known to both the mux and the URL the server
// advertises to clients, so it lives in one place.
const coreBasePath = "/core"

// streamablePath is where the full-profile Streamable HTTP endpoint is mounted.
const streamablePath = "/mcp"

// requireAgentKey rejects a request that carries no agent key (401), one
// whose source IP has exhausted its authentication-attempt budget (429,
// without even asking Mesh API — see checkAuthRateLimit), or a key the Mesh
// API does not accept (403), before it reaches an MCP transport. limiter may
// be nil to disable the rate-limit check (e.g. in a test that isn't
// exercising it).
//
// The key travels with every Streamable HTTP request. These endpoints
// accept it from headers only: a key in the query string would
// be repeated in every request URL, where proxies and tools tend to log it.
// (The legacy SSE connect step keeps the query fallback for EventSource.)
func requireAgentKey(cache *agentSessionCache, limiter *ipRateLimiter, what string, next http.Handler) http.Handler {
	return requireCredential(cache, limiter, what, nil, profileFull, next)
}

// requireCredential is requireAgentKey with OAuth support. With oauth set, a
// request that carries no credential, or an OAuth access token the Mesh API
// rejects, gets 401 and a WWW-Authenticate header pointing at the profile's
// protected-resource metadata — the only signal an OAuth client has that it
// should start (or restart) the authorization flow. A rejected agent key
// keeps its 403. A Mesh API that could not be reached is 503 for an OAuth
// token, not 401: 401 tells the client its token is dead and sends it off to
// refresh, which a gateway blip must not do to a valid one.
func requireCredential(cache *agentSessionCache, limiter *ipRateLimiter, what string, oauth *oauthResources, profile mcpProfile, next http.Handler) http.Handler {
	challenge := func(w http.ResponseWriter, r *http.Request) {
		if oauth != nil {
			w.Header().Set("WWW-Authenticate", oauth.challenge(r, profile))
		} else {
			w.Header().Set("WWW-Authenticate", `Bearer realm="evc-mesh"`)
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("agent_key") {
			http.Error(w, "Pass the agent key in a header (Authorization: Bearer agk_... or X-Agent-Key), not in the URL", http.StatusBadRequest)
			return
		}
		key := extractAgentKeyFromRequest(r)
		if key == "" {
			challenge(w, r)
			http.Error(w, "Missing credentials: provide Authorization: Bearer <OAuth access token or agk_ key> or X-Agent-Key header", http.StatusUnauthorized)
			return
		}
		viaOAuth := oauth != nil && isOAuthToken(key)
		if viaOAuth {
			// An OAuth token is re-verified about once a minute for as long as
			// it is in use (short cache, see defaultOAuthCacheTTL), so charging
			// the per-IP budget for every verification would let ordinary
			// traffic from a shared egress address starve itself. The budget
			// exists to bound guessing, so it is charged for rejections only —
			// below — and merely consulted here.
			if !cache.peekValid(key) && limiter.over(limiter.clientIP(r)) {
				w.Header().Set("Retry-After", "60")
				http.Error(w, "Too many authentication attempts from this address, retry in a minute", http.StatusTooManyRequests)
				return
			}
		} else if !cache.peekValid(key) && !checkAuthRateLimit(w, r, limiter) {
			return
		}
		session, err := cache.GetOrAuthenticate(r.Context(), key)
		if err != nil {
			log.Printf("%s auth failed for key %s...: %v", what, safeKeyPrefix(key), err)
			if viaOAuth {
				if !isCredentialRejection(err) {
					w.Header().Set("Retry-After", "5")
					http.Error(w, "Authentication temporarily unavailable", http.StatusServiceUnavailable)
					return
				}
				limiter.allow(limiter.clientIP(r)) // charge the rejection
				challenge(w, r)
				http.Error(w, "Invalid or expired access token", http.StatusUnauthorized)
				return
			}
			http.Error(w, "Authentication failed", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r.WithContext(mcpserver.ContextWithSession(r.Context(), session)))
	})
}

// refuseOAuthOnSSE rejects an OAuth access token presented at an SSE connect.
// The OAuth flow is advertised for the Streamable HTTP endpoints only: SSE
// keeps a long-lived stream, and a token that expires mid-stream would turn
// every later /message POST into a tool error instead of the 401 an OAuth
// client can act on.
func refuseOAuthOnSSE(w http.ResponseWriter, key string) bool {
	if !isOAuthToken(key) {
		return false
	}
	http.Error(w, "OAuth access tokens are supported on the streamable HTTP endpoints only; use an agent key for SSE", http.StatusUnauthorized)
	return true
}

// advertiseOptions configures which URL the SSE server hands a client in its
// `endpoint` event — the address the client will POST every subsequent JSON-RPC
// message to.
//
// This is deliberately not derived from the listen address. The server listens
// on 0.0.0.0 so that a published container port works at all, but 0.0.0.0 is a
// wildcard bind, not a destination: a client told to POST to
// http://0.0.0.0:8081/message has been handed an address it cannot dial. That
// is what made a correctly published MCP port look unreachable from outside the
// host while working fine from inside it.
//
// With MESH_MCP_PUBLIC_URL unset we advertise a relative path ("/message?...").
// Every MCP client resolves it against the URL it connected to, so the answer is
// automatically correct for localhost, for a published container port, and for
// any reverse proxy — none of which the server can guess on its own.
//
// Set MESH_MCP_PUBLIC_URL (e.g. https://mesh.example.com/mcp) to advertise
// absolute URLs instead, for clients that reject relative endpoints or for a
// proxy that rewrites the path.
func advertiseOptions(publicURL, basePath string) []sdkserver.SSEOption {
	var opts []sdkserver.SSEOption
	if basePath != "" {
		opts = append(opts, sdkserver.WithStaticBasePath(basePath))
	}
	if publicURL == "" {
		return append(opts, sdkserver.WithUseFullURLForMessageEndpoint(false))
	}
	return append(opts, sdkserver.WithBaseURL(strings.TrimSuffix(publicURL, "/")))
}

// dialableURL returns a URL an operator can paste into a client, for logging
// only. A wildcard listen host is reported as localhost, because that is the
// address that actually works from the machine reading the log.
func dialableURL(publicURL, host, port string) string {
	if publicURL != "" {
		return strings.TrimSuffix(publicURL, "/")
	}
	switch host {
	case "0.0.0.0", "::", "[::]", "":
		host = "localhost"
	}
	return fmt.Sprintf("http://%s:%s", host, port)
}

// readCounterFilePath returns the path for the optional read-counter JSON file
// from MESH_MCP_COUNTER_FILE. Empty means file flushing is disabled (the
// in-memory /read-counter endpoint remains active).
func readCounterFilePath() string {
	return strings.TrimSpace(os.Getenv("MESH_MCP_COUNTER_FILE"))
}

// buildSession creates an AgentSession from API response strings.
func buildSession(agentID, workspaceID, agentName, agentType string) (*mcpserver.AgentSession, error) {
	session, err := mcpserver.NewAgentSession(agentID, workspaceID, agentName, agentType)
	if err != nil {
		return nil, err
	}
	return &session, nil
}

// isOAuthToken reports whether credential is an OAuth access token (mot_...)
// rather than an agent key (agk_...). OAuth tokens are accepted only in the
// Authorization: Bearer header — never X-Agent-Key or the query string, the
// same places the Mesh API itself reads them from.
func isOAuthToken(credential string) bool {
	return strings.HasPrefix(credential, mcpserver.OAuthAccessTokenPrefix)
}

// extractAgentKeyFromRequest extracts the credential identifying the calling
// agent from an HTTP request: an agent API key (agk_...) from Authorization:
// Bearer, X-Agent-Key or (SSE connect only) ?agent_key=, or an OAuth access
// token (mot_...) from Authorization: Bearer.
func extractAgentKeyFromRequest(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); auth != "" {
		const bearerPrefix = "Bearer "
		// The auth scheme is case-insensitive (RFC 9110 §11.1); generic OAuth
		// libraries are free to send "bearer".
		if len(auth) > len(bearerPrefix) && strings.EqualFold(auth[:len(bearerPrefix)], bearerPrefix) {
			token := strings.TrimSpace(auth[len(bearerPrefix):])
			if strings.HasPrefix(token, "agk_") || isOAuthToken(token) {
				return token
			}
		}
	}
	if key := r.Header.Get("X-Agent-Key"); key != "" && strings.HasPrefix(key, "agk_") {
		return key
	}
	if key := r.URL.Query().Get("agent_key"); key != "" && strings.HasPrefix(key, "agk_") {
		return key
	}
	return ""
}

// safeKeyPrefix returns a safe prefix of the key for logging. An agent key's
// leading bytes are a workspace slug and a type marker; an OAuth token has no
// such structure — every byte after "mot_" is secret — so only its marker is
// ever logged.
func safeKeyPrefix(key string) string {
	if isOAuthToken(key) {
		return mcpserver.OAuthAccessTokenPrefix
	}
	if len(key) > 12 {
		return key[:12]
	}
	return key
}

// defaultSessionCacheTTL bounds how long a successful authentication is
// trusted before the key is re-checked against Mesh API. Without this, a
// revoked agent key kept authenticating successfully here indefinitely —
// GetOrAuthenticate never re-verified a key it had already accepted once,
// so revocation only took effect on the next process restart. Override via
// MESH_MCP_SESSION_CACHE_TTL_MIN.
const defaultSessionCacheTTL = 15 * time.Minute

// defaultAuthFailCacheTTL bounds how long a FAILED authentication is
// remembered, so a client (or attacker) retrying the exact same bad key
// doesn't force a fresh GET /api/v1/agents/me on every single request.
// Streamable HTTP (/mcp, /mcp/core) re-authenticates on every request
// (WithStateLess(true)), so before this a bad-key loop turned 1:1 into load
// on Mesh API. Override via MESH_MCP_AUTH_FAIL_CACHE_SEC.
const defaultAuthFailCacheTTL = 30 * time.Second

// defaultOAuthCacheTTL bounds how long a successfully verified OAuth access
// token is trusted. Much shorter than defaultSessionCacheTTL on purpose: an
// agent key is revoked by an administrator and lag is tolerable, but an OAuth
// grant is revoked by the user from a settings page that promises the
// connection stops, and an access token also expires by itself (about an
// hour), so a long cache would keep honouring a dead one. Override via
// MESH_MCP_OAUTH_CACHE_TTL_SEC.
const defaultOAuthCacheTTL = 60 * time.Second

const (
	defaultMaxSessionCacheEntries = 4096
	defaultMaxNegCacheEntries     = 4096
	defaultMaxRegistryClients     = 1024
)

// agentSessionCache caches authenticated agent sessions by agent key.
//
// Two independent TTLs bound how long an entry is trusted without asking
// Mesh API again — see defaultSessionCacheTTL and defaultAuthFailCacheTTL
// for what each defends against. Zero-value ttl/negTTL (e.g. a bare
// &agentSessionCache{apiURL: ...} in a test) fall back to those defaults via
// sessionTTL()/failTTL() rather than caching nothing or everything forever;
// use newAgentSessionCache to build one from the environment instead.
type agentSessionCache struct {
	mu                 sync.RWMutex
	cache              map[string]sessionCacheEntry
	negCache           map[string]negCacheEntry
	apiURL             string
	publicURL          string
	ttl                time.Duration // positive entry TTL; <=0 = use defaultSessionCacheTTL
	oauthTTL           time.Duration // positive TTL for OAuth access tokens; <=0 = use defaultOAuthCacheTTL
	negTTL             time.Duration // negative entry TTL; <=0 = use defaultAuthFailCacheTTL
	maxCacheEntries    int           // <=0 = use defaultMaxSessionCacheEntries
	maxNegCacheEntries int           // <=0 = use defaultMaxNegCacheEntries
	stopCh             chan struct{}
	closeOnce          sync.Once
}

type sessionCacheEntry struct {
	session   *mcpserver.AgentSession
	expiresAt time.Time
}

type negCacheEntry struct {
	err       error
	expiresAt time.Time
}

// newAgentSessionCache builds a cache with TTLs read from the environment
// (or their defaults) and starts a background goroutine that evicts expired
// entries. Without that eviction, a stream of distinct never-valid keys —
// exactly the traffic negCache exists to absorb — would grow it without
// bound between successful lookups (which are the only other place entries
// are removed, via the delete(c.negCache, key) in GetOrAuthenticate).
func newAgentSessionCache(apiURL, publicURL string) *agentSessionCache {
	c := &agentSessionCache{
		apiURL:             apiURL,
		publicURL:          publicURL,
		ttl:                envDurationMinutes("MESH_MCP_SESSION_CACHE_TTL_MIN", defaultSessionCacheTTL),
		oauthTTL:           envDurationSeconds("MESH_MCP_OAUTH_CACHE_TTL_SEC", defaultOAuthCacheTTL),
		negTTL:             envDurationSeconds("MESH_MCP_AUTH_FAIL_CACHE_SEC", defaultAuthFailCacheTTL),
		maxCacheEntries:    defaultMaxSessionCacheEntries,
		maxNegCacheEntries: defaultMaxNegCacheEntries,
		stopCh:             make(chan struct{}),
	}
	go c.evictExpiredLoop()
	return c
}

// Close stops the background cache-eviction goroutine cleanly.
func (c *agentSessionCache) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		if c.stopCh != nil {
			close(c.stopCh)
		}
	})
}

func (c *agentSessionCache) cacheCap() int {
	if c.maxCacheEntries > 0 {
		return c.maxCacheEntries
	}
	return defaultMaxSessionCacheEntries
}

func (c *agentSessionCache) negCacheCap() int {
	if c.maxNegCacheEntries > 0 {
		return c.maxNegCacheEntries
	}
	return defaultMaxNegCacheEntries
}

func (c *agentSessionCache) sessionTTL() time.Duration {
	if c.ttl <= 0 {
		return defaultSessionCacheTTL
	}
	return c.ttl
}

// entryTTL is how long a fresh successful verification of key is trusted.
func (c *agentSessionCache) entryTTL(key string) time.Duration {
	if !isOAuthToken(key) {
		return c.sessionTTL()
	}
	ttl := c.oauthTTL
	if ttl <= 0 {
		ttl = defaultOAuthCacheTTL
	}
	if base := c.sessionTTL(); base < ttl {
		ttl = base
	}
	return ttl
}

func (c *agentSessionCache) failTTL() time.Duration {
	if c.negTTL <= 0 {
		return defaultAuthFailCacheTTL
	}
	return c.negTTL
}

func (c *agentSessionCache) sweepExpiredLocked(now time.Time) {
	for k, e := range c.cache {
		if !now.Before(e.expiresAt) {
			delete(c.cache, k)
		}
	}
	for k, e := range c.negCache {
		if !now.Before(e.expiresAt) {
			delete(c.negCache, k)
		}
	}
}

func (c *agentSessionCache) evictExpiredLoop() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			now := time.Now()
			c.mu.Lock()
			c.sweepExpiredLocked(now)
			c.mu.Unlock()
		}
	}
}

func (c *agentSessionCache) evictCacheForInsertLocked(key string, now time.Time) {
	if _, exists := c.cache[key]; exists {
		return
	}
	capLimit := c.cacheCap()
	if len(c.cache) < capLimit {
		return
	}
	for k, e := range c.cache {
		if !now.Before(e.expiresAt) {
			delete(c.cache, k)
		}
	}
	for len(c.cache) >= capLimit {
		var earliestKey string
		var earliest time.Time
		first := true
		for k, e := range c.cache {
			if first || e.expiresAt.Before(earliest) {
				earliestKey = k
				earliest = e.expiresAt
				first = false
			}
		}
		if first {
			break
		}
		delete(c.cache, earliestKey)
	}
}

func (c *agentSessionCache) evictNegCacheForInsertLocked(key string, now time.Time) {
	if _, exists := c.negCache[key]; exists {
		return
	}
	capLimit := c.negCacheCap()
	if len(c.negCache) < capLimit {
		return
	}
	for k, e := range c.negCache {
		if !now.Before(e.expiresAt) {
			delete(c.negCache, k)
		}
	}
	for len(c.negCache) >= capLimit {
		var earliestKey string
		var earliest time.Time
		first := true
		for k, e := range c.negCache {
			if first || e.expiresAt.Before(earliest) {
				earliestKey = k
				earliest = e.expiresAt
				first = false
			}
		}
		if first {
			break
		}
		delete(c.negCache, earliestKey)
	}
}

// peekValid reports whether key already has a live, unexpired entry in the
// positive cache — no network access, no side effects. Callers use it to
// decide whether a request needs to spend per-IP rate-limit budget at all:
// a request presenting an already-known-good key must not compete for the
// same budget that exists to bound authentication attempts against a
// NOT-yet-cached key (see checkAuthRateLimit's call sites in main.go).
// Without this, the Streamable HTTP transport — which re-authenticates on
// every single tool call by design — would spend budget on ordinary,
// already-authenticated traffic and could spuriously 429 a well-behaved
// client well under any actual abuse.
func (c *agentSessionCache) peekValid(key string) bool {
	now := time.Now()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.cache == nil {
		return false
	}
	entry, ok := c.cache[key]
	return ok && now.Before(entry.expiresAt)
}

// GetOrAuthenticate returns a cached session or authenticates and caches it.
func (c *agentSessionCache) GetOrAuthenticate(ctx context.Context, key string) (*mcpserver.AgentSession, error) {
	now := time.Now()

	c.mu.RLock()
	if c.cache != nil {
		if entry, ok := c.cache[key]; ok && now.Before(entry.expiresAt) {
			c.mu.RUnlock()
			return entry.session, nil
		}
	}
	if c.negCache != nil {
		if entry, ok := c.negCache[key]; ok && now.Before(entry.expiresAt) {
			c.mu.RUnlock()
			return nil, entry.err
		}
	}
	c.mu.RUnlock()

	// Authenticate via REST API.
	client := mcpserver.NewRESTClient(c.apiURL, key)
	client.SetForwardedOrigin(c.publicURL)
	agentInfo, err := client.GetAgentMe(ctx)
	if err != nil {
		authErr := fmt.Errorf("authentication failed: %w", err)
		// Only a real rejection (a 4xx verdict — see isCredentialRejection) is
		// worth remembering as a negative entry. A transient gateway blip
		// (502/503/504, or a network error before any response), an API 500,
		// or its own rate limiter answering 429 would otherwise get a valid
		// credential stuck failing for up to failTTL() after Mesh API
		// recovers.
		if isCredentialRejection(err) {
			now := time.Now()
			c.mu.Lock()
			if c.negCache == nil {
				c.negCache = make(map[string]negCacheEntry)
			}
			c.evictNegCacheForInsertLocked(key, now)
			c.negCache[key] = negCacheEntry{err: authErr, expiresAt: now.Add(c.failTTL())}
			c.mu.Unlock()
		}
		return nil, authErr
	}

	agentID, _ := agentInfo["id"].(string)
	workspaceID, _ := agentInfo["workspace_id"].(string)
	agentName, _ := agentInfo["name"].(string)
	agentType, _ := agentInfo["agent_type"].(string)

	session, err := mcpserver.NewAgentSession(agentID, workspaceID, agentName, agentType)
	if err != nil {
		return nil, fmt.Errorf("invalid agent data: %w", err)
	}

	now = time.Now()
	c.mu.Lock()
	if c.cache == nil {
		c.cache = make(map[string]sessionCacheEntry)
	}
	c.evictCacheForInsertLocked(key, now)
	c.cache[key] = sessionCacheEntry{session: &session, expiresAt: now.Add(c.entryTTL(key))}
	if c.negCache != nil {
		delete(c.negCache, key)
	}
	c.mu.Unlock()

	log.Printf("SSE: authenticated agent %s (ID: %s)", agentName, agentID)
	return &session, nil
}

// serverRegistry caches per-agent REST clients keyed by agent API key, bounded
// by maxClients with LRU eviction.
type serverRegistry struct {
	mu         sync.Mutex
	cache      map[string]*list.Element
	lru        *list.List // front = most recently used, back = least recently used
	maxClients int        // <=0 = use defaultMaxRegistryClients
	apiURL     string
	publicURL  string
}

type registryEntry struct {
	key    string
	client *mcpserver.RESTClient
}

func (r *serverRegistry) clientCap() int {
	if r.maxClients > 0 {
		return r.maxClients
	}
	return defaultMaxRegistryClients
}

// GetClient returns a cached REST client for the given agent key, creating one if needed.
func (r *serverRegistry) GetClient(key string) *mcpserver.RESTClient {
	if isOAuthToken(key) {
		// Not cached: OAuth tokens rotate about hourly per user, so a cache
		// keyed by token would grow for the life of the process and keep every
		// past token in memory. A client is cheap (it shares the default
		// transport), and the session behind it is cached separately.
		client := mcpserver.NewRESTClient(r.apiURL, key)
		client.SetForwardedOrigin(r.publicURL)
		return client
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cache != nil {
		if elem, ok := r.cache[key]; ok {
			if r.lru != nil {
				r.lru.MoveToFront(elem)
			}
			return elem.Value.(*registryEntry).client
		}
	}

	client := mcpserver.NewRESTClient(r.apiURL, key)
	client.SetForwardedOrigin(r.publicURL)

	if r.cache == nil {
		r.cache = make(map[string]*list.Element)
	}
	if r.lru == nil {
		r.lru = list.New()
	}
	capLimit := r.clientCap()
	for len(r.cache) >= capLimit {
		back := r.lru.Back()
		if back == nil {
			break
		}
		r.lru.Remove(back)
		if evicted, ok := back.Value.(*registryEntry); ok {
			delete(r.cache, evicted.key)
		}
	}
	elem := r.lru.PushFront(&registryEntry{key: key, client: client})
	r.cache[key] = elem
	return client
}
