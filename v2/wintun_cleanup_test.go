package v2

import "testing"

func TestWinTunCleanupHelpers(t *testing.T) {
	if got := winTunExpectedDesc("internal"); got != "internal Tunnel" {
		t.Fatalf("winTunExpectedDesc = %q, want %q", got, "internal Tunnel")
	}
	if got := winTunExpectedDesc("  "); got != "" {
		t.Fatalf("expected empty description, got %q", got)
	}
	if !matchesWinTunDesc("@oem12.inf,%desc%;internal Tunnel", "internal Tunnel") {
		t.Fatalf("expected INF-prefixed match")
	}
	if matchesWinTunDesc("WireGuard Tunnel", "internal Tunnel") {
		t.Fatalf("did not expect WireGuard Tunnel to match")
	}
	if got := composeWinNetLUID(53, 0x123456); got != 0x0035_123456_000000 {
		t.Fatalf("composeWinNetLUID = 0x%016x", got)
	}
}

func TestShouldRemoveStaleWinTun(t *testing.T) {
	const expected = "internal Tunnel"
	cases := []struct {
		name       string
		desc       string
		friendly   string
		present    bool
		hasProblem bool
		hasTable   bool
		found      bool
		operStatus uint32
		want       bool
	}{
		{
			name:       "keeps live adapter with OperStatus Up",
			desc:       expected,
			present:    true,
			hasTable:   true,
			found:      true,
			operStatus: winIfOperStatusUp,
			want:       false,
		},
		{
			name:       "ignores unrelated adapter",
			desc:       "WireGuard Tunnel",
			present:    false,
			hasProblem: true,
			hasTable:   true,
			found:      true,
			operStatus: 2,
			want:       false,
		},
		{
			name:       "removes disconnected stale internal Tunnel",
			desc:       expected,
			friendly:   expected,
			present:    true,
			hasTable:   true,
			found:      true,
			operStatus: 2,
			want:       true,
		},
		{
			name:     "removes unattached present stub when adapter table available",
			desc:     expected,
			present:  true,
			hasTable: true,
			found:    false,
			want:     true,
		},
		{
			name:       "removes phantom or problem devnode even without table",
			desc:       expected,
			present:    false,
			hasProblem: false,
			hasTable:   false,
			want:       true,
		},
		{
			name:       "removes broken present devnode even without table",
			desc:       expected,
			present:    true,
			hasProblem: true,
			hasTable:   false,
			want:       true,
		},
		{
			name:     "keeps healthy present adapter when adapter table unavailable",
			desc:     expected,
			present:  true,
			hasTable: false,
			want:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := shouldRemoveStaleWinTun(expected, tc.desc, tc.friendly, tc.present, tc.hasProblem, tc.hasTable, tc.found, tc.operStatus)
			if got != tc.want {
				t.Fatalf("shouldRemoveStaleWinTun = %v, want %v", got, tc.want)
			}
		})
	}
}
