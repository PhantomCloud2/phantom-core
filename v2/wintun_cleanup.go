package v2

import "strings"

func winTunExpectedDesc(tunnelType string) string {
	trimmed := strings.TrimSpace(tunnelType)
	if trimmed == "" {
		return ""
	}
	return trimmed + " Tunnel"
}

func matchesWinTunDesc(desc, expected string) bool {
	if desc == "" || expected == "" {
		return false
	}
	return strings.EqualFold(desc, expected) ||
		strings.HasSuffix(strings.ToLower(desc), ";"+strings.ToLower(expected))
}

// shouldRemoveStaleWinTun reports whether a matching Wintun devnode is a true
// orphan that is safe to force-remove.
//
// Only phantom (!present) or broken (DN_HAS_PROBLEM) devnodes are removed,
// mirroring wintun.dll's own orphan cleanup. Healthy present adapters are kept
// even when disconnected, so adapters being created, torn down, or owned by
// another process are never force-removed.
func shouldRemoveStaleWinTun(expectedDesc, desc, friendly string, present, hasProblem bool) bool {
	if !matchesWinTunDesc(desc, expectedDesc) && !matchesWinTunDesc(friendly, expectedDesc) {
		return false
	}
	return !present || hasProblem
}
