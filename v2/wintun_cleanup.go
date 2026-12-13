package v2

import "strings"

const winIfOperStatusUp uint32 = 1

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

func composeWinNetLUID(ifType, luidIndex uint32) uint64 {
	if ifType == 0 && luidIndex == 0 {
		return 0
	}
	return (uint64(ifType) << 48) | (uint64(luidIndex&0xFFFFFF) << 24)
}

func shouldRemoveStaleWinTun(expectedDesc, desc, friendly string, present, hasProblem, hasTable, found bool, operStatus uint32) bool {
	if !matchesWinTunDesc(desc, expectedDesc) && !matchesWinTunDesc(friendly, expectedDesc) {
		return false
	}
	if found && operStatus == winIfOperStatusUp {
		return false
	}
	if !present || hasProblem {
		return true
	}
	return hasTable
}
