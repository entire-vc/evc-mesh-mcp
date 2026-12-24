package mcp

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

func syntheticSharedBinding() sharedResultBinding {
	return sharedResultBinding{
		Version: 1, SourceTaskID: "11111111-1111-4111-8111-111111111111",
		ExportID: "22222222-2222-4222-8222-222222222222", ResultName: " Canary — exact name ",
		ResultRevision: 9007199254740993, HeadSHA: strings.Repeat("a", 40),
		PreviewRef:  "https://preview.example.test/a%2Fb?q=exact#C",
		ScopeSHA256: strings.Repeat("b", 64), PublisherID: "33333333-3333-4333-8333-333333333333",
		ReceiverID: "44444444-4444-4444-8444-444444444444", EnvelopeSHA256: strings.Repeat("c", 64),
	}
}

func TestSharedResultBindingExactRoundTrip(t *testing.T) {
	want := syntheticSharedBinding()
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got sharedResultBinding
	if err := strictSharedJSON(raw, &got); err != nil || !got.valid() || got != want {
		t.Fatalf("binding changed: %#v; %v", got, err)
	}
}

func TestSharedResultBindingMutations(t *testing.T) {
	raw, _ := json.Marshal(syntheticSharedBinding())
	var original map[string]json.RawMessage
	if err := json.Unmarshal(raw, &original); err != nil {
		t.Fatal(err)
	}
	assertRefused := func(t *testing.T, data []byte) {
		t.Helper()
		var b sharedResultBinding
		if strictSharedJSON(data, &b) == nil && b.valid() {
			t.Fatalf("invalid binding accepted: %s", data)
		}
	}
	for field := range original {
		for _, mutation := range []string{"missing", "null", "false", "[]", "{}", `""`, `1.5`} {
			t.Run(field+"/"+mutation, func(t *testing.T) {
				copy := make(map[string]json.RawMessage, len(original))
				for k, v := range original {
					copy[k] = v
				}
				if mutation == "missing" {
					delete(copy, field)
				} else {
					copy[field] = json.RawMessage(mutation)
				}
				data, _ := json.Marshal(copy)
				assertRefused(t, data)
			})
		}
	}
	for _, data := range []string{
		strings.Replace(string(raw), `"version":1`, `"Version":1`, 1),
		strings.Replace(string(raw), `"version":1`, `"version":1,"Version":1`, 1),
		strings.Replace(string(raw), `"version":1`, `"version":2`, 1),
		strings.Replace(string(raw), `"version":1`, `"version":1,"version":1`, 1),
		strings.Replace(string(raw), `"version":1`, `"version":1,"private-source-canary":"x"`, 1),
		strings.Replace(string(raw), `9007199254740993`, `9223372036854775808`, 1),
		strings.Replace(string(raw), `9007199254740993`, `0`, 1),
		strings.Replace(string(raw), `"version":1`, `"version":1.0`, 1),
		string(raw) + `{}`,
	} {
		assertRefused(t, []byte(data))
	}
}

func TestSharedResultCanonicalGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/shared_result_canonical_v2.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		DesignVersion int    `json:"design_version"`
		DesignSHA256  string `json:"design_sha256"`
		Cases         []struct {
			Input     string `json:"input"`
			Canonical string `json:"canonical"`
			SHA256    string `json:"sha256"`
		} `json:"cases"`
	}
	if err := strictSharedJSON(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.DesignVersion != 2 || fixture.DesignSHA256 != sharedResultDesignSHA256 || len(fixture.Cases) < 3 {
		t.Fatal("missing exact design pin/goldens")
	}
	for i, golden := range fixture.Cases {
		got, err := canonicalSharedJSON([]byte(golden.Input))
		if err != nil || string(got) != golden.Canonical || sharedHash(got) != golden.SHA256 {
			t.Fatalf("golden %d differs: %q, %v", i, got, err)
		}
	}
}

func TestSharedResultCanonicalRejectsLossyJSON(t *testing.T) {
	for _, raw := range []string{
		`{"secret":1,"secret":2}`, `{"x":1,"\u0078":2}`, `{"x":1.0}`, `{"x":1e2}`,
		`{"x":9223372036854775808}`, `{"x":-9223372036854775809}`, `{"x":NaN}`,
		`{"x":"\ud800"}`, `{"x":"\udc00"}`, `{"x":"\ud800\u0041"}`,
		`{"x":"\ud800\ud800"}`, `{"ключ":"value"}`, `{} {}`, "\xef\xbb\xbf{}",
		"{\"x\":\"\xff\"}", strings.Repeat("[", 66) + strings.Repeat("]", 66),
		`{"x":"` + strings.Repeat("x", 2*sharedResultMaxBytes) + `"}`,
	} {
		if _, err := canonicalSharedJSON([]byte(raw)); err != errSharedWire {
			t.Fatalf("lossy JSON did not fail safely: %.70q, %v", raw, err)
		}
	}
	if got, err := canonicalSharedJSON([]byte(`{"x":"\ud83d\ude80","y":"\\ud800"}`)); err != nil || string(got) != `{"x":"🚀","y":"\\ud800"}` {
		t.Fatalf("valid surrogate pair/escaped backslash refused: %s %v", got, err)
	}
}

func sharedWaitRequest(t *testing.T, mutate func(map[string]any)) mcpsdk.CallToolRequest {
	t.Helper()
	args := map[string]any{
		"task_id": "55555555-5555-4555-8555-555555555555", "on": "shared_result",
		"disclosure_id":         "66666666-6666-4666-8666-666666666666",
		"shared_result_binding": syntheticSharedBinding(), "session_id": " exact session ",
		"turn_id": " exact turn ", "note": " exact note ",
	}
	if mutate != nil {
		mutate(args)
	}
	raw, err := json.Marshal(map[string]any{"params": map[string]any{"name": "wait_for", "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	var request mcpsdk.CallToolRequest
	if err := json.Unmarshal(raw, &request); err != nil {
		t.Fatal(err)
	}
	return request
}

func TestSharedResultArmExactSessionAndInt64(t *testing.T) {
	binding := syntheticSharedBinding()
	task, body, err := sharedResultWaitBody(sharedWaitRequest(t, nil), binding.ReceiverID)
	if err != nil || task != "55555555-5555-4555-8555-555555555555" ||
		body["shared_result_binding"] != binding || body["session_id"] != " exact session " ||
		body["turn_id"] != " exact turn " || body["note"] != " exact note " {
		t.Fatalf("arm lost exact binding/session/integers: %#v %v", body, err)
	}
	if _, exists := body["task_id"]; exists {
		t.Fatal("route task must not be copied into body")
	}
	request := sharedWaitRequest(t, nil)
	request.Params.RawArguments = nil
	if _, _, err := sharedResultWaitBody(request, binding.ReceiverID); err != errSharedWire {
		t.Fatal("decoded SDK values accepted without original wire bytes")
	}
}

func TestSharedResultArmRejectsForeignReceiverAndFallbacks(t *testing.T) {
	for _, receiver := range []string{"", "77777777-7777-4777-8777-777777777777"} {
		if _, _, err := sharedResultWaitBody(sharedWaitRequest(t, nil), receiver); err != errSharedWire {
			t.Fatal("foreign receiver accepted")
		}
	}
	for _, key := range []string{"Task_ID", "Shared_Result_Binding", "target_task_id", "result_name", "target_condition", "registration", "until", "manual", "private-source-canary"} {
		for _, v := range []any{nil, "", "x"} {
			request := sharedWaitRequest(t, func(args map[string]any) { args[key] = v })
			if _, _, err := sharedResultWaitBody(request, syntheticSharedBinding().ReceiverID); err != errSharedWire {
				t.Fatalf("cross-kind/unknown field accepted: %s", key)
			}
		}
	}
	for _, key := range []string{"task_id", "on", "disclosure_id", "shared_result_binding", "session_id", "turn_id", "note"} {
		request := sharedWaitRequest(t, func(args map[string]any) { args[key] = nil })
		if _, _, err := sharedResultWaitBody(request, syntheticSharedBinding().ReceiverID); err != errSharedWire {
			t.Fatalf("null field accepted: %s", key)
		}
	}
	for _, mutate := range []func(map[string]any){
		func(a map[string]any) { a["task_id"] = syntheticSharedBinding().SourceTaskID },
		func(a map[string]any) { a["task_id"] = "55555555" },
		func(a map[string]any) { delete(a, "session_id") },
		func(a map[string]any) { a["session_id"] = strings.Repeat("x", 201) },
		func(a map[string]any) { a["on"] = "result" },
	} {
		if _, _, err := sharedResultWaitBody(sharedWaitRequest(t, mutate), syntheticSharedBinding().ReceiverID); err != errSharedWire {
			t.Fatal("invalid arm accepted")
		}
	}
}
