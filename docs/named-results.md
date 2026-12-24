# Named result observer (wire v1)

This new capability requires a compatible installed consumer and API. Tool
schema support alone does not establish that an installation can observe or
deliver results. Install the backward-compatible consumer first, then the
additive API migration and API, then this MCP version.

## Receiver

Call `wait_for` on receiver task B with the following arguments. Replace the
example identities, HEAD and evidence reference with the actual binding:

```json
{
  "task_id": "11111111-1111-4111-8111-111111111111",
  "on": "result",
  "target_task_id": "22222222-2222-4222-8222-222222222222",
  "result_name": "Review decision",
  "result_head_sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "result_preview_ref": "https://preview.example.com/review?q=A%2Fb#section",
  "result_publisher_id": "33333333-3333-4333-8333-333333333333",
  "session_id": "receiver-session",
  "turn_id": "receiver-turn"
}
```

`task_id` identifies B; `target_task_id` identifies source A. All five target/result
fields are required for `on=result`. The generic command client sends one
`POST /api/v1/tasks/{B}/wait` with the remaining arguments, including session
fields. Optional `note` retains its existing meaning. The receipt contains
`wait.id` (the registration ID), `kind=result` and the complete binding.

| Field | Contract |
| --- | --- |
| `target_task_id` | Source task UUID in the same workspace; cannot be B |
| `result_name` | Exact, nonblank artifact name, 1–500 characters |
| `result_head_sha` | Exact full lowercase 40- or 64-hex HEAD |
| `result_preview_ref` | Exact HTTPS URL with a hostname or `artifact:UUID`, at most 2048 characters |
| `result_publisher_id` | Source owner's UUID: must equal A's current agent/user `assignee_id` when registered |

Result binding strings are preserved without trimming, shortening or URL
normalization. A later source reassignment does not change the pinned publisher.
The API verifies ownership, workspace and receiver permissions. No dependency
edge is created, `parent_task_id` is untouched, and A can stay open.

Malformed or missing bindings, self-waits, `result_*` fields on other kinds,
and card/CI/time/registration arguments on `on=result` are refused. Explicit
empty, null or zero values are not silently dropped. A refusal creates no
outcome and does not release the checkout. The client returns an older API's
HTTP status, error code, message and details without retry or fallback to
`on=card` or `on=manual`. Existing `on=card` behavior remains unchanged,
including `target_condition=artifact_published` and its dependency semantics.

## Producer

The pinned publisher authenticates and uses the existing `upload_artifact`
tool on A. No separate publisher endpoint is needed:

```json
{
  "task_id": "22222222-2222-4222-8222-222222222222",
  "name": "Review decision",
  "artifact_type": "data",
  "content": "The decision and its supporting evidence.",
  "metadata": {
    "mesh_named_result": {
      "version": 1,
      "outcome": "approved",
      "head_sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      "preview_ref": "https://preview.example.com/review?q=A%2Fb#section",
      "source_url": "https://evidence.example.com/decision"
    }
  }
}
```

`UploadedBy` comes from authentication, never from metadata. The source task,
artifact name, authenticated publisher, `artifact_type=data` and the complete
v1 envelope must match. `source_url` is an HTTPS URL to the actual decision or
fixture proof. `outcome` is exactly `approved` or `rejected`; publish a refusal
as `rejected` with the same binding. Freeform content, comments and other
metadata do not count as decisions. After insertion the reserved envelope and
result identity are immutable; unrelated metadata may be supplemented.

The consumer scans paginated source artifacts, including existing exact matches
from before registration. Duplicate matching events with the same outcome
produce one delivery. Conflicting approved/rejected events found before
delivery produce an invalid/conflict wake without approval. The durable wake
includes artifact UUID, source URL, binding and explicit outcome. A rejected
result is a refusal; delivery does not grant business or merge permission.
Later decision revisions require a new binding/registration and do not revoke
an already delivered result. Artifact deletion is not approval. Resolved waits
do not redeliver after restart; cancellation and supersession suppress late
wakes for an old wait ID or receiver session.

## Inspect and cancel

These are existing REST routes, not additional MCP tools. Set `MESH_API_URL`
to your API base URL, `RESULT_RECEIVER_ID` to B, and `RESULT_WAIT_ID` to the
registration's `wait.id`. Use the receiver's authorized credentials:

```sh
curl --fail-with-body --silent --show-error \
  --header "X-Agent-Key: $MESH_AGENT_KEY" \
  "$MESH_API_URL/api/v1/tasks/$RESULT_RECEIVER_ID/wait?wait_id=$RESULT_WAIT_ID"

curl --fail-with-body --silent --show-error --request POST \
  --header "X-Agent-Key: $MESH_AGENT_KEY" \
  --header 'Content-Type: application/json' \
  --data '{"resolution":"cancelled","cause":"observer cancelled by receiver"}' \
  "$MESH_API_URL/api/v1/tasks/$RESULT_RECEIVER_ID/waits/$RESULT_WAIT_ID/resolve"
```

Inspect returns the exact wait row, including its binding and resolution.
Cancel uses the wait's owning receiver identity or an authorized operator.
Its response is `{"wait": <receipt>, "resolved": true}`. Repeating the same
resolution returns `resolved:false` and the stored row; a conflicting prior
resolution returns `409`. No comment is written by the resolve route.

## Installation receipt and rollback

Verify the installed runtime version/commit and `tools/list` schema, then
register an authorized fixture through the installed `wait_for` tool. Assert
the exact binding in both the response and inspect receipt; check approved,
rejected and cancellation through the compatible consumer. Record the runtime
commit, command, receipt and rollback anchor. This transport unit alone does
not certify any downstream workflow or decision as ready.

To roll back, first stop new result declarations, cancel active result waits,
then restore the prior MCP/API/consumer binaries while retaining additive
schema and existing receipts. A schema downgrade must either prove safe on a
clean schema or fail closed with stored result rows; it must not discard them.
