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
}

func TestShouldRemoveStaleWinTun(t *testing.T) {
	const expected = "internal Tunnel"
	cases := []struct {
		name       string
		desc       string
		friendly   string
		present    bool
		hasProblem bool
		want       bool
	}{
		{
			name:       "ignores unrelated adapter even if phantom and broken",
			desc:       "WireGuard Tunnel",
			present:    false,
			hasProblem: true,
			want:       false,
		},
		{
			name:     "keeps healthy present adapter matched by desc and friendly",
			desc:     expected,
			friendly: expected,
			present:  true,
			want:     false,
		},
		{
			name:       "removes phantom devnode",
			desc:       expected,
			present:    false,
			hasProblem: false,
			want:       true,
		},
		{
			name:       "removes broken present devnode",
			desc:       expected,
			present:    true,
			hasProblem: true,
			want:       true,
		},
		{
			name:     "removes INF-prefixed phantom devnode",
			desc:     "@oem12.inf,%desc%;internal Tunnel",
			present:  false,
			want:     true,
		},
		{
			name:       "removes broken devnode matched only by friendly name",
			friendly:   expected,
			present:    true,
			hasProblem: true,
			want:       true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := shouldRemoveStaleWinTun(expected, tc.desc, tc.friendly, tc.present, tc.hasProblem)
			if got != tc.want {
				t.Fatalf("shouldRemoveStaleWinTun = %v, want %v", got, tc.want)
			}
		})
	}
}
