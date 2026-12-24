package mcp

import (
	"sort"
	"strings"
)

// recallTopScore returns the highest "score" field among items, and whether any
// item carried a numeric score at all (items missing "score" are not evidence
// of irrelevance — they just cannot be judged, which is treated the same as
// "gate failed" by the caller).
func recallTopScore(items []any) (float64, bool) {
	best := 0.0
	found := false
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		score, ok := m["score"].(float64)
		if !ok {
			continue
		}
		if !found || score > best {
			best = score
			found = true
		}
	}
	return best, found
}

// rerankRecallItems moves candidates that match the query's own key, or the
// caller's project/scope, ahead of items the server scored higher on text/
// vector similarity alone. It is a stable sort on a small integer boost, so two
// items with the same boost (including boost 0, the common case) keep the
// server's original relevance order — this only ever reorders across boost
// tiers, never within one.
//
// The boost is intentionally coarse (an int, not a score blend): the "score"
// field is an RRF fusion value on its own scale, and folding a structural match
// into it invites exactly the kind of silent cross-scale arithmetic that has
// broken ranking here before (see graphBoostReserve's comment on base vs.
// composite_score). Keeping the two separate means the threshold gate above can
// keep judging actual relevance while this only judges "is this what the
// caller is clearly pointing at".
//
// Since 2026-10-03 the boost-0 tail additionally gets importance tie-bands:
// see bandUnboostedByImportance.
func rerankRecallItems(items []any, query, projectID, scope string) []any {
	if len(items) == 0 {
		return items
	}
	type ranked struct {
		item  any
		boost int
	}
	qLower := strings.ToLower(query)
	out := make([]ranked, len(items))
	for i, it := range items {
		boost := 0
		if m, ok := it.(map[string]any); ok {
			if key, _ := m["key"].(string); key != "" {
				boost += keyMatchBoost(strings.ToLower(key), qLower)
			}
			if projectID != "" {
				if pid, _ := m["project_id"].(string); pid == projectID {
					boost++
				}
			}
			if scope != "" {
				if sc, _ := m["scope"].(string); sc == scope {
					boost++
				}
			}
		}
		out[i] = ranked{item: it, boost: boost}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].boost > out[j].boost })
	result := make([]any, len(out))
	// The boost sort is stable, so every boost tier keeps server order inside
	// it; the boost-0 items therefore form one contiguous tail starting at the
	// first unboosted position. Only that tail is eligible for the importance
	// tie-bands below — a structural match (key/project/scope) is a stronger
	// statement than any score-band argument and must not be re-judged.
	tailStart := len(out)
	for i, r := range out {
		if r.boost == 0 {
			tailStart = i
			break
		}
	}
	for i, r := range out {
		result[i] = r.item
	}
	if tailStart < len(result) {
		bandUnboostedByImportance(result[tailStart:])
	}
	return result
}

// recallScoreBandEps is how close two fused server scores must be for the pair
// to count as a server tie. RRF fusion values on a page of results are small
// and tightly clustered (p10 adjacent gap 0.39%, median 2.3% of ~0.011), so an
// absolute epsilon is a usable "same band" test. 0.001 ≈ 9% of a typical fused
// score: wide enough to cover the cluster noise the tie-band is aimed at,
// narrow enough that it can never vault an item across a real relevance gap.
// The value sits in the middle of a measured plateau (0.0008 and 0.0012 give
// the same replay top-3; 0.002 and above collapse the gain entirely), so it is
// not a knife-edge tuning point.
const recallScoreBandEps = 0.001

// bandUnboostedByImportance reorders only the score-TIES among unboosted items.
//
// Why: the 2026-10-03 replay fixture (222 real logged recall calls, 188
// measurable used keys) showed per-item top-3 of 62% with the plain boost sort
// — 71 misses, and in most of them the used key sat at server rank 4-9 behind
// items the fused score put within a fraction of a percent of it. The used
// keys are overwhelmingly curated knowledge (solution-*, decision-*,
// learning-*, doc-*), while the near-tied items crowding them out are
// frequently episodic (episode-*, session-checkpoint-*), and importance_score
// is exactly the server-curated field that encodes that distinction (pinned
// 1.0 > incident 0.85 > decision 0.80 > learning 0.70 > fact 0.60 > none 0.50
// > checkpoint 0.30). So within a score band — where the server itself
// expresses no meaningful preference — the more important item goes first.
//
// Blast radius is bounded by construction: it only ever swaps items the server
// scored within recallScoreBandEps of each other, only within the boost-0
// tail, and it is a stable sort, so equal importance keeps server order. It
// cannot touch the gate (recallTopScore and the noise/overlap checks read all
// items regardless of order) and cannot change response size beyond which
// three items get full content. On the replay fixture: tune split 58/96 ->
// 63/96 (+6 gains, 1 loss), gate-loss 0, garbage queries unaffected.
func bandUnboostedByImportance(tail []any) {
	if len(tail) < 2 {
		return
	}
	scoreOf := func(it any) (float64, bool) {
		m, ok := it.(map[string]any)
		if !ok {
			return 0, false
		}
		s, ok := m["score"].(float64)
		return s, ok
	}
	// Band construction needs the tail in fused-score order so a band head is
	// the band's highest score. Server pages arrive score-descending in
	// practice, but ties and legacy rows without a score make that an
	// assumption, not a contract — one stable pre-sort removes it (equal or
	// missing scores keep server order; unscored rows sort last).
	sort.SliceStable(tail, func(i, j int) bool {
		si, okI := scoreOf(tail[i])
		sj, okJ := scoreOf(tail[j])
		switch {
		case !okI && !okJ:
			return false
		case !okI:
			return false // unscored sorts after scored
		case !okJ:
			return true
		default:
			return si > sj
		}
	})
	// A band is anchored at its HIGHEST score: every following item whose score
	// is within recallScoreBandEps of the band head joins it, and the first item
	// further away starts the next band. Head-anchoring, not adjacent-gap
	// chaining: a chain of within-eps ADJACENT gaps (0.0120, 0.0115, 0.0110,
	// 0.0105, ...) would let one band grow unboundedly and vault items across a
	// cumulative gap the server did express a preference over (measured on the
	// replay fixture: chaining drops the tune top-3 from 63 to 57).
	// Items without a score start their own band and never merge.
	start := 0
	headScore, hasHead := scoreOf(tail[0])
	flush := func(end int) {
		sort.SliceStable(tail[start:end], func(i, j int) bool {
			impI, _ := tail[start+i].(map[string]any)
			impJ, _ := tail[start+j].(map[string]any)
			// missing importance_score sorts as 0: an item the server never
			// graded loses a band tie-break, it does not win one.
			vi, vj := 0.0, 0.0
			if impI != nil {
				vi, _ = impI["importance_score"].(float64)
			}
			if impJ != nil {
				vj, _ = impJ["importance_score"].(float64)
			}
			return vi > vj
		})
	}
	for i := 1; i < len(tail); i++ {
		s, ok := scoreOf(tail[i])
		if !ok || !hasHead || headScore-s > recallScoreBandEps {
			flush(i)
			start = i
			headScore, hasHead = s, ok
		}
	}
	flush(len(tail))
}

// recallKeyTokenMinShared is how many distinct 4+ char key tokens must appear
// in the query before a key counts as "pointed at". One shared token is not a
// pointer: replayed over 222 real logged recall calls the old
// any-one-token rule demoted used memories out of the top 3 (per-item top-3
// 60% in server order -> 53% reranked) because common tokens such as "spark",
// "mesh" or "decision" lift whatever key happens to contain them.
const recallKeyTokenMinShared = 3

// keyMatchBoost scores how strongly a memory's key matches the query text:
// exact match highest, one containing the other next, then several shared
// hyphen/underscore-delimited tokens (4+ chars each, recallKeyTokenMinShared of
// them, to skip noise like "the" or "p2a"). All inputs are expected already
// lower-cased by the caller.
func keyMatchBoost(key, query string) int {
	switch {
	case key == query:
		return 3
	case strings.Contains(query, key) || strings.Contains(key, query):
		return 2
	}
	shared := 0
	seen := map[string]bool{}
	for _, tok := range strings.FieldsFunc(key, func(r rune) bool { return r == '-' || r == '_' }) {
		if len(tok) >= 4 && !seen[tok] && strings.Contains(query, tok) {
			seen[tok] = true
			shared++
		}
	}
	if shared >= recallKeyTokenMinShared {
		return 1
	}
	return 0
}

// recallContentChars caps the content of every item in the default (compact)
// recall view. Measured on live traffic: responses averaged ~8k chars
// per response, almost all of it content nobody reads past the first lines. A cut
// item says so and carries its full length; full=true or get_memory(key)
// returns it whole.
const recallContentChars = 300

// recallCompactFields is the allow-list of fields kept per item in the compact
// view. Everything else (scope, importance_score, created_at and the other
// write-path bookkeeping, dedup hash, decay scores, version...) is dropped:
// it restates the order or is only useful to the server, and a live probe
// (2026-10) put the bookkeeping at ~140 bytes of a ~600-byte
// item. graph_boost/provenance stay because they change how a reader must
// interpret the hit. Timestamps and scores-of-the-write-path are full=true
// fields now.
var recallCompactFields = []string{
	"key", "tags", "score", "graph_boost", "provenance",
}

// compactRecallItems projects every item onto the compact view.
func compactRecallItems(items []any) []any {
	out := make([]any, len(items))
	for i, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			out[i] = it
			continue
		}
		out[i] = compactRecallItem(m)
	}
	return out
}

// compactRecallItem returns a copy of m limited to recallCompactFields plus
// content cut to recallContentChars (rune-safe). A cut is marked by a trailing
// ellipsis in the content itself — the content_truncated/content_chars fields
// are no longer returned; get_memory(key) or full=true
// fetches the whole entry. project_id is kept only for project-scoped entries
// (it is what get_memory needs to disambiguate the key); archived/status
// survive only while they carry a non-default value, so include_archived
// callers still see the ones that matter.
func compactRecallItem(m map[string]any) map[string]any {
	out := make(map[string]any, len(recallCompactFields)+4)
	for _, f := range recallCompactFields {
		if v, ok := m[f]; ok {
			out[f] = v
		}
	}
	if sc, _ := m["scope"].(string); sc == "project" {
		if v, ok := m["project_id"]; ok {
			out["project_id"] = v
		}
	}
	if a, ok := m["archived"].(bool); ok && a {
		out["archived"] = a
	}
	if st, _ := m["status"].(string); st != "" && st != "active" {
		out["status"] = st
	}
	content, ok := m["content"].(string)
	if !ok {
		// Entries the server already reduced to key+snippet keep the snippet.
		if sn, ok := m["snippet"]; ok {
			out["content"] = sn
		}
		return out
	}
	if r := []rune(content); len(r) > recallContentChars {
		out["content"] = string(r[:recallContentChars]) + "…"
	} else {
		out["content"] = content
	}
	return out
}

// graphBoostReserve returns how many of the caller's `limit` slots may be spent on
// graph-expanded neighbours.
//
// Why a reserve rather than ranking the two sets together: base items carry `score`
// (RRF over the two retrieval arms) and graph neighbours carry `composite_score`
// from a separate traversal. They are different fields on different scales, and in
// practice every observed neighbour scores below every base hit — so sorting the
// union on a common key does not balance the two, it silently drops graph boost
// entirely. A reserve makes the trade explicit and tunable instead of an accident
// of score distributions.
//
// The reserve is a ceiling, not a quota: unused slots stay with the base results.
func graphBoostReserve(limit int) int {
	if limit < 2 {
		return 0 // never spend the caller's only slot on a neighbour
	}
	reserve := limit / 4
	if reserve < 1 {
		reserve = 1
	}
	return reserve
}

// mergeGraphResults folds hop>0 graph-expanded items into the base result, marking
// them with graph_boost=true.
//
// The merged result NEVER exceeds limit. Graph neighbours take the tail slots of
// the page, displacing the weakest base hits; they are not appended on top of a
// full page. Appending (as this used to) meant recall(limit=10) handed
// back 20 rows while the response still echoed "limit": 10 — the caller could not
// see that it had been overserved, and half of what arrived was not what it asked
// for. Every agent's mandatory wake-up recall paid that cost on every spawn.
func mergeGraphResults(base, graph map[string]any, limit int) map[string]any {
	baseItems, _ := base["items"].([]any)

	// Collect IDs already present in base result.
	seenIDs := make(map[string]bool, len(baseItems))
	for _, item := range baseItems {
		if m, ok := item.(map[string]any); ok {
			if id, ok2 := m["id"].(string); ok2 {
				seenIDs[id] = true
			}
		}
	}

	// Select eligible neighbours first, so the base page is only shortened by the
	// number of neighbours actually available.
	maxBoost := graphBoostReserve(limit)
	graphItems, _ := graph["items"].([]any)
	picked := make([]any, 0, maxBoost)
	for _, item := range graphItems {
		if len(picked) >= maxBoost {
			break // reserve exhausted — discard remaining graph-only items
		}
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		hopRaw := m["hop_distance"]
		hop, _ := hopRaw.(float64) // JSON numbers unmarshal as float64
		if hop <= 0 {
			continue // rrf-seeded hit already in base
		}
		id, _ := m["id"].(string)
		if seenIDs[id] {
			continue
		}
		m["graph_boost"] = true
		picked = append(picked, m)
		seenIDs[id] = true
	}

	if len(picked) == 0 {
		return base
	}

	// Make room for the neighbours rather than growing the page past the limit.
	if keep := limit - len(picked); len(baseItems) > keep {
		if keep < 0 {
			keep = 0
		}
		baseItems = baseItems[:keep]
	}
	merged := append(baseItems, picked...)

	// Belt and braces: whatever the arithmetic above, the caller's bound holds.
	if len(merged) > limit {
		merged = merged[:limit]
	}

	out := make(map[string]any, len(base))
	for k, v := range base {
		out[k] = v
	}
	out["items"] = merged
	out["total"] = len(merged)
	out["graph_boost_count"] = len(picked)
	return out
}
