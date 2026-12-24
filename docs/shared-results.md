# Scoped owner-result wire

Contract pin: Mesh design `b48a51bd-d450-4248-a848-ea6c0ef900a8`, version 2,
UTF-8 body SHA-256
`8bdace7afaaa03ca4763e0903ebf2dd5b67cda07a685d1415540f59d8fa951e9`.
The agreed API fixture is `internal/mcp/testdata/shared_result_wire_v2.json`,
artifact `1cdfdc0c-b632-43bc-90f0-2479755ea6f3`, SHA-256
`a80afe7df04282097d08e1ef7fe7cf693448560f28133f8b0927fe4bad2a5c7d`.
The tests pin both hashes. Canonicalization goldens additionally use Python's
`sort_keys=True, separators=(',', ':'), ensure_ascii=False` independently.

Run the executable contract check from the repository root:

```sh
./scripts/test-shared-result-contract.sh
```

Exact successful script output (run through the fleet limiter before pushing):

```text
shared_result wire contract PASS (design v2; API fixture, tools, projection, redaction, capability, int64, v12 regressions)
```

This command checks exact binding and API fixture roundtrips; nested unknown,
missing, null and mistyped fields; canonical envelope/scope digests; exact file
bytes, sorted manifests and the aggregate 8-file/1-MiB limit; owner preview,
consent, activation and revocation serialization; receiver/session/generation/
epoch consistency and int64 values above 2^53; foreign receiver, sibling artifact
and no-consent refusal with positive controls; output/error/log redaction;
redirect refusal; disabled/absent capability; and v12 named-result regressions.
HTTP fixtures represent the external API transport only. API RBAC, real consent,
DB transactions and storage authorization require the API owner's disposable
integration checks; these HTTP fixtures do not prove them.

All options default off. Authenticated stdio can opt in using both
`MESH_MCP_SHARED_RESULT_CAPABILITY=1` and `MESH_MCP_SHARED_RESULT_EXPOSURE=1`.
Registration also requires a strict positive
`GET /api/v1/shared-result-capabilities` response: version 1, capability
`shared_result`, enabled true, canonicalization `mesh_shared_result_v1`,
max_content_bytes 1048576 and max_files 8. Missing/old/disabled/malformed API
responses expose neither the new tools nor the new wait schema. Every call
rechecks API capability. A session negotiated while enabled can still revoke an
existing disclosure after the API reports a known `enabled=false`; this sends
the exact digest/epoch request to the API's normal authority checks and returns
only the revoked receipt, without an envelope or bytes. All other shared-result
operations, including new grants, arm and content, remain refused. Missing or
malformed capability and local opt-out never permit revoke. Restart discovery
after changing capability settings. SSE remains disabled because its shared
catalog cannot negotiate discovery per authenticated receiver. Ordinary configs
are unchanged; v12 support never implies shared-result capability.

The additive tools are:

| Tool | Closed arguments |
| --- | --- |
| stage_result_export | task_id (source UUID), request (stage_request), idempotency_key (UUID) |
| preview_result_export | export_id |
| preview_result_export_content | export_id, artifact_id |
| authorize_result_disclosure | export_id, request (consent_request), idempotency_key |
| publish_result_disclosure | disclosure_id, request (grant_mutation), idempotency_key |
| revoke_result_disclosure | disclosure_id, request (grant_mutation), idempotency_key |
| get_result_disclosure | disclosure_id, shared_result_binding |
| get_result_disclosure_content | disclosure_id, artifact_id, shared_result_binding |

Request objects are defined by the pinned fixture and the closed tool schemas.
POST tools require the caller's durable UUID idempotency key and send it as a
header, never in the API body. Repeat a lost-answer operation with the same key
and exact request. Staging carries inline base64 bytes; it grants no source ACL.
Pre-consent content uses only the publisher/owner preview route. Receiver reads
require their authenticated identity in the exact binding, verify the consented
envelope and reject files outside that manifest before requesting bytes. The API
rechecks actual authority and consent on every request. No route follows redirects
or returns a source artifact URL. Publication operations retain the checkout.

`wait_for` adds `on=shared_result` only after successful negotiation. Its exact
arguments are task_id (receiver UUID), on, disclosure_id, shared_result_binding,
and nonempty session_id; turn_id and note are optional. No card/CI/manual/v12
fields are accepted in this branch, including explicit nulls. Shared fields on
another wait kind are refused. There is no fallback. The wait's UUID idempotency
header is derived from the exact receiver/task/session/binding/body and survives
process restart. Checkout fences ride on staging and wait mutations. Only a
closed, consistent accepted-wait receipt clears the local checkout. The API's
ordinary outcome note is removed from the receiver projection, even if supplied
by the caller; source summaries are outside the approved export.

Original JSON is checked before schema validation. Floats, int64 overflow,
duplicate/non-ASCII keys, trailing JSON, invalid UTF-8, lone surrogates and
oversized/deep documents fail closed. Binding/session strings never pass through
SDK coercion, trimming or URL/Unicode normalization. Canonical output preserves
int64, recursive ASCII key order and exact UTF-8 bytes (including U+2028/U+2029).
Only closed approved fields are serialized. API bodies, decoder diagnostics,
unknown keys, transport URLs and private source values never enter returned errors
or MCP logs. Existing v12 tools, schema and source-read checks remain separate.

Installation, production migrations, real authorities/grants/consent, Billing
access and live disclosure are outside this implementation's authorization.
