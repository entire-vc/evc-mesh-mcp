#!/bin/sh
set -eu
cd "$(dirname "$0")/.."

# Only this contract and the unchanged v12 named-result regression scenarios.
# Full package/repository suites belong to the MR pipeline.
if output=$(go test ./internal/mcp -run '^(TestSharedResult|TestWaitForResult_|TestUploadArtifact_NamedResult|TestEveryToolIsAnnotated)' -count=1 -timeout=90s 2>&1); then
  printf '%s\n' 'shared_result wire contract PASS (design v2; API fixture, tools, projection, redaction, capability, int64, v12 regressions)'
else
    printf '%s\n' "$output" >&2
    exit 1
fi
