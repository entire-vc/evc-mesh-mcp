package mcp

import (
	"os"
	"regexp"
	"strings"
)

const (
	// toolRecordOwnerDecision is the published name of the canonical-decision writer.
	toolRecordOwnerDecision = "record_owner_decision"

	// envLegacyToolAliases opts a deployment into registering legacy tool aliases
	// next to their current ones. Off by default, so tools/list of the published
	// binary carries only current names.
	envLegacyToolAliases = "MESH_MCP_LEGACY_TOOL_ALIASES"
	// envLegacyDecisionAlias names the legacy alias registered for
	// record_owner_decision when envLegacyToolAliases is enabled. Empty by
	// default so no deployment-specific alias ships in the published binary.
	envLegacyDecisionAlias = "MESH_MCP_LEGACY_DECISION_ALIAS"
	// envDeciderUsername names the human recorded as decided_by when
	// record_owner_decision links a decision to a gated task. Empty means
	// "the workspace owner".
	envDeciderUsername = "MESH_MCP_DECIDER_USERNAME"
)

func legacyToolAliasesEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(envLegacyToolAliases))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

var legacyDecisionAliasRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// legacyDecisionAlias returns the configured legacy alias for
// record_owner_decision when both envLegacyToolAliases and
// envLegacyDecisionAlias are set, the alias matches strict MCP tool-name
// syntax (^[a-zA-Z0-9_-]{1,64}$), and it does not collide with a built-in tool.
func legacyDecisionAlias() string {
	if !legacyToolAliasesEnabled() {
		return ""
	}
	alias := strings.TrimSpace(os.Getenv(envLegacyDecisionAlias))
	if !legacyDecisionAliasRe.MatchString(alias) {
		return ""
	}
	if _, collides := toolKinds[alias]; collides {
		return ""
	}
	return alias
}
