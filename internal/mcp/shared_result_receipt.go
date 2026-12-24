package mcp

import (
	"encoding/json"
	"time"
)

var (
	sharedBindingRule = sharedObject(map[string]sharedRule{
		"version": sharedVersion, "source_task_id": sharedUUID, "export_id": sharedUUID, "result_name": sharedText(500), "result_revision": sharedPositive,
		"head_sha": sharedSHA, "preview_ref": sharedPreviewRef, "scope_sha256": sharedDigestRule, "publisher_id": sharedUUID, "receiver_id": sharedUUID, "envelope_sha256": sharedDigestRule,
	})
	sharedWaitRule = sharedObject(map[string]sharedRule{
		"task_id": sharedUUID, "on": sharedEnum("shared_result"), "disclosure_id": sharedUUID, "shared_result_binding": sharedBindingRule, "session_id": sharedText(200),
		"turn_id": sharedString(func(s string) bool { return len([]rune(s)) <= 200 }), "note": sharedString(func(s string) bool { return len([]rune(s)) <= 4096 }),
	}, "turn_id", "note")
	sharedSnapshot = sharedObject(map[string]sharedRule{
		"version": sharedVersion, "revision": sharedPositive, "state": sharedEnum("pending", "approved", "rejected", "conflict", "error", "revoked", "cancelled", "superseded"), "envelope_sha256": sharedDigestRule, "authorization_epoch": sharedPositive,
	})
	sharedCompactArtifact = sharedObject(map[string]sharedRule{"artifact_id": sharedUUID, "sha256": sharedDigestRule, "size_bytes": sharedInt(0, sharedResultMaxBytes)})
	sharedManifest        = sharedObject(map[string]sharedRule{
		"version": sharedVersion, "wait_id": sharedUUID, "receiver_task_id": sharedUUID, "receiver_id": sharedUUID, "receiver_session_id": sharedText(200), "checkout_generation": sharedPositive,
		"intent_id": sharedUUID, "binding": sharedBindingRule, "disclosure_id": sharedUUID, "export_id": sharedUUID, "authority_generation": sharedPositive,
		"owner_consent_receipt_id": sharedUUID, "authorization_epoch": sharedPositive, "revision": sharedPositive, "outcome": sharedOutcome,
		"artifacts": sharedArray(sharedCompactArtifact, sharedResultMaxFiles), "outbox_event_id": sharedUUID,
	})
	sharedReceipt = sharedObject(map[string]sharedRule{
		"id": sharedUUID, "task_id": sharedUUID, "agent_id": sharedUUID, "kind": sharedEnum("shared_result"), "disclosure_id": sharedUUID,
		"receiver_session_id": sharedText(200), "checkout_generation": sharedPositive, "shared_result_binding": sharedBindingRule, "shared_result_snapshot": sharedSnapshot,
		"shared_result_manifest": sharedManifest,
	}, "shared_result_manifest")
	sharedAcceptedWait = sharedObject(map[string]sharedRule{
		"released": {map[string]any{"type": "boolean", "const": true}, func(v any) bool { return v == true }}, "wait": sharedReceipt, "comment_id": sharedUUID,
		"task": sharedObject(map[string]sharedRule{"id": sharedUUID, "status": sharedEnum("in_progress"), "assignee_id": sharedUUID}),
		"outcome": sharedObject(map[string]sharedRule{
			"id": sharedUUID, "task_id": sharedUUID, "agent_id": sharedUUID, "kind": sharedEnum("wait"), "wait_id": sharedUUID, "session_id": sharedText(200),
			"wait_server_observed": {map[string]any{"type": "boolean", "const": true}, func(v any) bool { return v == true }}, "note": sharedText(4096), "created_at": sharedString(func(s string) bool { _, err := time.Parse(time.RFC3339Nano, s); return err == nil }),
		}, "note"),
	})
)

func sharedReceiptValid(m map[string]any) bool {
	if !sharedReceipt.check(m) {
		return false
	}
	b, snap := sharedMap(m["shared_result_binding"]), sharedMap(m["shared_result_snapshot"])
	if b["receiver_id"] != m["agent_id"] || b["source_task_id"] == m["task_id"] || snap["envelope_sha256"] != b["envelope_sha256"] {
		return false
	}
	if manifest, ok := m["shared_result_manifest"]; ok {
		mft := sharedMap(manifest)
		for outer, inner := range map[string]string{"id": "wait_id", "task_id": "receiver_task_id", "agent_id": "receiver_id", "receiver_session_id": "receiver_session_id", "checkout_generation": "checkout_generation", "disclosure_id": "disclosure_id"} {
			if m[outer] != mft[inner] {
				return false
			}
		}
		if !sharedEqual(b, mft["binding"]) || b["export_id"] != mft["export_id"] || snap["revision"] != mft["revision"] || snap["authorization_epoch"] != mft["authorization_epoch"] || snap["state"] != mft["outcome"] {
			return false
		}
		lastID := ""
		var total int64
		for _, v := range mft["artifacts"].([]any) {
			a := sharedMap(v)
			id := a["artifact_id"].(string)
			if id <= lastID {
				return false
			}
			lastID = id
			total += sharedNumber(a["size_bytes"])
		}
		if total > sharedResultMaxBytes {
			return false
		}
	}
	return true
}
func sharedAcceptedValid(m map[string]any, taskID, receiver string, body map[string]any) bool {
	if !sharedAcceptedWait.check(m) {
		return false
	}
	w, task, outcome := sharedMap(m["wait"]), sharedMap(m["task"]), sharedMap(m["outcome"])
	if !sharedReceiptValid(w) || w["task_id"] != taskID || w["agent_id"] != receiver || w["disclosure_id"] != body["disclosure_id"] || w["receiver_session_id"] != body["session_id"] || !sharedEqual(w["shared_result_binding"], body["shared_result_binding"]) {
		return false
	}
	return task["id"] == taskID && task["assignee_id"] == receiver && outcome["task_id"] == taskID && outcome["agent_id"] == receiver && outcome["wait_id"] == w["id"] && outcome["session_id"] == body["session_id"]
}
func sharedEqual(a, b any) bool {
	// Inputs are either checked parsed JSON or the closed binding DTO. Reparse
	// marshalled structs through UseNumber before canonical comparison.
	ar, err := json.Marshal(a)
	if err != nil {
		return false
	}
	br, err := json.Marshal(b)
	if err != nil {
		return false
	}
	ac, err := canonicalSharedJSON(ar)
	if err != nil {
		return false
	}
	bc, err := canonicalSharedJSON(br)
	return err == nil && string(ac) == string(bc)
}
