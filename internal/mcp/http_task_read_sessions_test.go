package mcp

import (
	"testing"
	"time"
)

func TestHTTPTaskReadSessionsTTLAndLRU(t *testing.T) {
	now := time.Unix(100, 0)
	cache := newHTTPTaskReadSessions(2, time.Minute, func() time.Time { return now })
	a := httpTaskReadSessionKey{sessionID: "a"}
	b := httpTaskReadSessionKey{sessionID: "b"}
	c := httpTaskReadSessionKey{sessionID: "c"}
	cache.open(a)
	cache.open(b)

	now = now.Add(30 * time.Second)
	if cache.lookup(a) == nil {
		t.Fatal("live session missing")
	}
	cache.open(c)
	if cache.lookup(b) != nil || cache.lookup(a) == nil || cache.lookup(c) == nil || len(cache.entries) != 2 {
		t.Fatal("opening a third session must evict the least recently used session")
	}

	now = now.Add(30 * time.Second)
	if cache.lookup(a) != nil || cache.lookup(c) == nil || len(cache.entries) != 1 {
		t.Fatal("session must expire at its original deadline even after recent use")
	}

	now = now.Add(30 * time.Second)
	cache.open(a)
	if cache.lookup(c) != nil || cache.lookup(a) == nil || len(cache.entries) != 1 {
		t.Fatal("opening a session must discard expired entries")
	}
}

func TestHTTPTaskReadSessionBoundsTaskAndCommentHistory(t *testing.T) {
	cache := newTaskReadCache(2, 2)
	cache.plan("a").commit()
	cache.plan("b").commit()
	cache.plan("a")
	cache.plan("c").commit()
	if cache.plan("b").prior != nil || cache.plan("a").prior == nil || cache.plan("c").prior == nil {
		t.Fatal("inserting a third task must evict the least recently used task")
	}

	for _, includeAuto := range []bool{false, true} {
		for _, id := range []string{"1", "2", "3"} {
			plan := cache.plan("a")
			plan.filterComments([]any{map[string]any{"id": id}}, includeAuto)
			plan.commit()
		}
	}
	memo := cache.plan("a").prior
	if len(memo.commentsSummary) > 2 || len(memo.commentsFull) > 2 {
		t.Fatal("comment history exceeded its limit")
	}
	for _, includeAuto := range []bool{false, true} {
		_, dropped := cache.plan("a").filterComments([]any{map[string]any{"id": "3"}}, includeAuto)
		if dropped != 1 {
			t.Fatal("most recently returned comment must remain cached")
		}
	}
}
