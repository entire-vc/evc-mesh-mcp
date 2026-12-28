package mcp

import (
	"container/list"
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

const (
	httpTaskReadSessionTTL      = time.Hour
	httpTaskReadSessionLimit    = 128
	httpTaskReadSessionMaxTasks = 32
)

type httpTaskReadSessionKey struct {
	sessionID   string
	agentID     uuid.UUID
	workspaceID uuid.UUID
}

type httpTaskReadSession struct {
	key       httpTaskReadSessionKey
	expiresAt time.Time
	cache     *taskReadCache
}

type httpTaskReadSessions struct {
	mu      sync.Mutex
	entries map[httpTaskReadSessionKey]*list.Element
	lru     list.List
	limit   int
	ttl     time.Duration
	now     func() time.Time
}

func newHTTPTaskReadSessions(limit int, ttl time.Duration, now func() time.Time) *httpTaskReadSessions {
	return &httpTaskReadSessions{
		entries: make(map[httpTaskReadSessionKey]*list.Element),
		limit:   limit,
		ttl:     ttl,
		now:     now,
	}
}

func (s *httpTaskReadSessions) open(key httpTaskReadSessionKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, elem := range s.entries {
		if !now.Before(elem.Value.(httpTaskReadSession).expiresAt) {
			s.remove(elem)
		}
	}
	if len(s.entries) >= s.limit {
		s.remove(s.lru.Back())
	}
	s.entries[key] = s.lru.PushFront(httpTaskReadSession{
		key:       key,
		expiresAt: now.Add(s.ttl),
		cache:     newTaskReadCache(httpTaskReadSessionMaxTasks, maxTaskCommentsLimit),
	})
}

func (s *httpTaskReadSessions) lookup(key httpTaskReadSessionKey) *taskReadCache {
	s.mu.Lock()
	defer s.mu.Unlock()
	elem := s.entries[key]
	if elem == nil {
		return nil
	}
	entry := elem.Value.(httpTaskReadSession)
	if !s.now().Before(entry.expiresAt) {
		s.remove(elem)
		return nil
	}
	s.lru.MoveToFront(elem)
	return entry.cache
}

func (s *httpTaskReadSessions) close(key httpTaskReadSessionKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if elem := s.entries[key]; elem != nil {
		s.remove(elem)
	}
}

// remove is called with mu held.
func (s *httpTaskReadSessions) remove(elem *list.Element) {
	delete(s.entries, elem.Value.(httpTaskReadSession).key)
	s.lru.Remove(elem)
}

type httpTaskReadCacheKey struct{}
type httpTaskReadInitializeKey struct{}

// WithHTTPTaskReadSessions scopes get_task deltas to authenticated legacy MCP
// sessions on a shared Streamable HTTP daemon. The SDK stays stateless: the
// session header is consumed here so it cannot attach requests to the SDK's
// shared transport state. The upstream API still authorizes each task read.
func WithHTTPTaskReadSessions(next http.Handler) http.Handler {
	sessions := newHTTPTaskReadSessions(httpTaskReadSessionLimit, httpTaskReadSessionTTL, time.Now)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		agent := SessionFromContext(ctx)
		if agent == nil {
			next.ServeHTTP(w, r)
			return
		}

		id := r.Header.Get(mcpsdk.HeaderSessionID)
		key := httpTaskReadSessionKey{sessionID: id, agentID: agent.AgentID, workspaceID: agent.WorkspaceID}
		if !mcpsdk.IsModernProtocol(r.Header.Get(mcpsdk.HeaderProtocolVersion)) {
			switch r.Method {
			case http.MethodPost:
				// The SDK parses initialize and invokes this only after a
				// successful handshake, before writing the response.
				ctx = context.WithValue(ctx, httpTaskReadInitializeKey{}, func() {
					key := httpTaskReadSessionKey{sessionID: uuid.NewString(), agentID: agent.AgentID, workspaceID: agent.WorkspaceID}
					sessions.open(key)
					w.Header().Set(mcpsdk.HeaderSessionID, key.sessionID)
				})
				if id != "" {
					if cache := sessions.lookup(key); cache != nil {
						ctx = context.WithValue(ctx, httpTaskReadCacheKey{}, cache)
					}
				}
			case http.MethodDelete:
				sessions.close(key)
			}
		}

		r = r.WithContext(ctx)
		if id != "" {
			r.Header = r.Header.Clone()
			r.Header.Del(mcpsdk.HeaderSessionID)
		}
		next.ServeHTTP(w, r)
	})
}
