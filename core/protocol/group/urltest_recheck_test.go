package group

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/urltest"
	"github.com/sagernet/sing-box/log"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
)

type fakeOutbound struct {
	tag       string
	networks  []string
	dialCalls atomic.Int32
	dialErr   error
	dialFn    func(ctx context.Context, attempt int32) (net.Conn, error)
}

func (f *fakeOutbound) Type() string           { return "fake" }
func (f *fakeOutbound) Tag() string            { return f.tag }
func (f *fakeOutbound) Network() []string      { return f.networks }
func (f *fakeOutbound) Dependencies() []string { return nil }
func (f *fakeOutbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	n := f.dialCalls.Add(1)
	if f.dialFn != nil {
		return f.dialFn(ctx, n)
	}
	if f.dialErr != nil {
		return nil, f.dialErr
	}
	return nil, errors.New("fake dial failure")
}
func (f *fakeOutbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, errors.New("unsupported")
}

func newTestURLTestGroup(t *testing.T, outbounds []adapter.Outbound, interval, idleTimeout time.Duration) (*URLTestGroup, *urltest.HistoryStorage, pause.Manager) {
	t.Helper()
	history := urltest.NewHistoryStorage()
	ctx := service.ContextWithDefaultRegistry(context.Background())
	ctx = service.ContextWithPtr(ctx, history)
	ctx = pause.WithDefaultManager(ctx)
	pauseMgr := service.FromContext[pause.Manager](ctx)
	group, err := NewURLTestGroup(ctx, nil, log.NewNOPFactory().Logger(), outbounds, "https://example.com/204", interval, 50, idleTimeout, false)
	if err != nil {
		t.Fatalf("NewURLTestGroup: %v", err)
	}
	group.lastActive.Store(time.Now())
	t.Cleanup(func() {
		_ = group.Close()
	})
	return group, history, pauseMgr
}

func TestRecheckDelay(t *testing.T) {
	want := []time.Duration{
		3 * time.Second,
		6 * time.Second,
		12 * time.Second,
		24 * time.Second,
		48 * time.Second,
		60 * time.Second,
		60 * time.Second,
		60 * time.Second,
		60 * time.Second,
	}
	for attempt, exp := range want {
		if got := recheckDelay(attempt); got != exp {
			t.Errorf("recheckDelay(%d) = %v, want %v", attempt, got, exp)
		}
	}
}

func TestScheduleRecheckIfAllDown(t *testing.T) {
	t.Run("schedules deduplicates and fires", func(t *testing.T) {
		node := &fakeOutbound{tag: "n1", networks: []string{"tcp", "udp"}}
		g, _, _ := newTestURLTestGroup(t, []adapter.Outbound{node}, 3*time.Minute, 30*time.Minute)
		g.recheckDelayFn = func(attempt int) time.Duration {
			if attempt == 0 {
				return 15 * time.Millisecond
			}
			return time.Hour
		}

		g.scheduleRecheckIfAllDown()
		g.recheckAccess.Lock()
		firstTimer := g.recheckTimer
		firstAttempt := g.recheckAttempt
		g.recheckAccess.Unlock()
		if firstTimer == nil || firstAttempt != 1 {
			t.Fatalf("expected timer scheduled with attempt=1, got timer=%v attempt=%d", firstTimer, firstAttempt)
		}

		// Calling again while pending must not schedule a second timer or bump attempt.
		g.scheduleRecheckIfAllDown()
		g.recheckAccess.Lock()
		sameTimer := g.recheckTimer == firstTimer
		sameAttempt := g.recheckAttempt
		g.recheckAccess.Unlock()
		if !sameTimer || sameAttempt != 1 {
			t.Fatalf("expected deduplicated timer and attempt=1, sameTimer=%v attempt=%d", sameTimer, sameAttempt)
		}

		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if node.dialCalls.Load() > 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if node.dialCalls.Load() == 0 {
			t.Fatal("expected recheck timer to invoke CheckOutbounds and dial node")
		}
	})

	t.Run("history present cancels timer and resets attempt", func(t *testing.T) {
		node := &fakeOutbound{tag: "n1", networks: []string{"tcp", "udp"}}
		g, history, _ := newTestURLTestGroup(t, []adapter.Outbound{node}, 3*time.Minute, 30*time.Minute)
		g.recheckDelayFn = func(int) time.Duration { return time.Hour }

		g.scheduleRecheckIfAllDown()
		history.StoreURLTestHistory("n1", &adapter.URLTestHistory{Time: time.Now(), Delay: 42})
		g.scheduleRecheckIfAllDown()

		g.recheckAccess.Lock()
		timer := g.recheckTimer
		attempt := g.recheckAttempt
		g.recheckAccess.Unlock()
		if timer != nil || attempt != 0 {
			t.Fatalf("expected timer nil and attempt=0 when history exists, got timer=%v attempt=%d", timer, attempt)
		}
	})

	t.Run("closed paused and idle do not schedule", func(t *testing.T) {
		node := &fakeOutbound{tag: "n1", networks: []string{"tcp"}}
		g, _, pauseMgr := newTestURLTestGroup(t, []adapter.Outbound{node}, 3*time.Minute, 30*time.Minute)
		g.recheckDelayFn = func(int) time.Duration { return time.Hour }

		pauseMgr.DevicePause()
		g.scheduleRecheckIfAllDown()
		if g.recheckTimer != nil {
			t.Fatal("expected no timer while device paused")
		}
		pauseMgr.DeviceWake()

		pauseMgr.NetworkPause()
		g.scheduleRecheckIfAllDown()
		if g.recheckTimer != nil {
			t.Fatal("expected no timer while network paused")
		}
		pauseMgr.NetworkWake()

		g.lastActive.Store(time.Now().Add(-31 * time.Minute))
		g.scheduleRecheckIfAllDown()
		if g.recheckTimer != nil {
			t.Fatal("expected no timer while idle")
		}
		g.lastActive.Store(time.Now())

		_ = g.Close()
		g.scheduleRecheckIfAllDown()
		if g.recheckTimer != nil {
			t.Fatal("expected no timer after Close")
		}
	})

	t.Run("Close and resetRecheck stop pending timer", func(t *testing.T) {
		node := &fakeOutbound{tag: "n1", networks: []string{"tcp"}}
		g, _, _ := newTestURLTestGroup(t, []adapter.Outbound{node}, 3*time.Minute, 30*time.Minute)
		g.recheckDelayFn = func(int) time.Duration { return time.Hour }

		g.scheduleRecheckIfAllDown()
		g.resetRecheck()
		g.recheckAccess.Lock()
		if g.recheckTimer != nil || g.recheckAttempt != 0 {
			g.recheckAccess.Unlock()
			t.Fatalf("expected resetRecheck to clear timer and attempt")
		}
		g.recheckAccess.Unlock()

		g.scheduleRecheckIfAllDown()
		_ = g.Close()
		g.recheckAccess.Lock()
		defer g.recheckAccess.Unlock()
		if g.recheckTimer != nil {
			t.Fatal("expected Close to clear pending timer")
		}
	})

	t.Run("PerformUpdateCheck schedules recheck when last history removed", func(t *testing.T) {
		node := &fakeOutbound{tag: "n1", networks: []string{"tcp"}}
		g, history, _ := newTestURLTestGroup(t, []adapter.Outbound{node}, 3*time.Minute, 30*time.Minute)
		g.recheckDelayFn = func(int) time.Duration { return time.Hour }
		s := &URLTest{group: g}

		history.StoreURLTestHistory("n1", &adapter.URLTestHistory{Time: time.Now(), Delay: 30})
		s.PerformUpdateCheck()
		if g.recheckTimer != nil {
			t.Fatal("expected no recheck while healthy")
		}

		history.DeleteURLTestHistory("n1")
		s.PerformUpdateCheck()
		g.recheckAccess.Lock()
		scheduled := g.recheckTimer != nil
		g.recheckAccess.Unlock()
		if !scheduled {
			t.Fatal("expected PerformUpdateCheck to schedule recheck when all histories are gone")
		}
	})
}

func TestURLTestFreshnessThreshold(t *testing.T) {
	staleNode := &fakeOutbound{tag: "stale", networks: []string{"tcp"}}
	freshNode := &fakeOutbound{tag: "fresh", networks: []string{"tcp"}}
	g, history, _ := newTestURLTestGroup(t, []adapter.Outbound{staleNode, freshNode}, 3*time.Minute, 30*time.Minute)
	g.recheckDelayFn = func(int) time.Duration { return time.Hour }

	now := time.Now()
	// Age = interval - 5s = 2m55s > interval * 9 / 10 (2m42s) -> must be re-tested.
	history.StoreURLTestHistory("stale", &adapter.URLTestHistory{
		Time:  now.Add(-(3*time.Minute - 5*time.Second)),
		Delay: 50,
	})
	// Age = 1s < 2m42s -> must be skipped.
	history.StoreURLTestHistory("fresh", &adapter.URLTestHistory{
		Time:  now.Add(-time.Second),
		Delay: 50,
	})

	_, _ = g.urlTest(context.Background(), false)

	if staleNode.dialCalls.Load() != 1 {
		t.Fatalf("expected stale node (age 2m55s) to be re-tested, got %d dial calls", staleNode.dialCalls.Load())
	}
	if freshNode.dialCalls.Load() != 0 {
		t.Fatalf("expected fresh node (age 1s) to be skipped, got %d dial calls", freshNode.dialCalls.Load())
	}
}

func TestTickInterval(t *testing.T) {
	node := &fakeOutbound{tag: "n1", networks: []string{"tcp"}}
	g1, _, _ := newTestURLTestGroup(t, []adapter.Outbound{node}, 3*time.Minute, 30*time.Minute)
	if got := g1.tickInterval(); got != defaultActiveProbeInterval {
		t.Fatalf("tickInterval(3m) = %v, want %v", got, defaultActiveProbeInterval)
	}
	g2, _, _ := newTestURLTestGroup(t, []adapter.Outbound{node}, 30*time.Second, 30*time.Minute)
	if got := g2.tickInterval(); got != 30*time.Second {
		t.Fatalf("tickInterval(30s) = %v, want 30s", got)
	}
}

func TestProbeSelectedOutbound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	dialServer := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}

	t.Run("healthy node succeeds once without mutating history", func(t *testing.T) {
		nodeA := &fakeOutbound{
			tag:      "a",
			networks: []string{"tcp"},
			dialFn:   func(ctx context.Context, _ int32) (net.Conn, error) { return dialServer(ctx) },
		}
		g, history, _ := newTestURLTestGroup(t, []adapter.Outbound{nodeA}, 3*time.Minute, 30*time.Minute)
		g.link = srv.URL
		g.activeProbeRetry = 5 * time.Millisecond
		origTime := time.Now().Add(-time.Minute)
		history.StoreURLTestHistory("a", &adapter.URLTestHistory{Time: origTime, Delay: 42})
		g.selectedOutboundTCP.Store(nodeA)

		g.probeSelectedOutbound(context.Background())

		if nodeA.dialCalls.Load() != 1 {
			t.Fatalf("expected 1 dial call, got %d", nodeA.dialCalls.Load())
		}
		h := history.LoadURLTestHistory("a")
		if h == nil || h.Delay != 42 || !h.Time.Equal(origTime) {
			t.Fatalf("expected history untouched on healthy probe, got %+v", h)
		}
	})

	t.Run("single transient failure does not switch", func(t *testing.T) {
		nodeA := &fakeOutbound{
			tag:      "a",
			networks: []string{"tcp"},
			dialFn: func(ctx context.Context, attempt int32) (net.Conn, error) {
				if attempt == 1 {
					return nil, errors.New("transient drop")
				}
				return dialServer(ctx)
			},
		}
		nodeB := &fakeOutbound{tag: "b", networks: []string{"tcp"}}
		g, history, _ := newTestURLTestGroup(t, []adapter.Outbound{nodeA, nodeB}, 3*time.Minute, 30*time.Minute)
		g.link = srv.URL
		g.activeProbeRetry = 5 * time.Millisecond
		history.StoreURLTestHistory("a", &adapter.URLTestHistory{Time: time.Now(), Delay: 40})
		history.StoreURLTestHistory("b", &adapter.URLTestHistory{Time: time.Now(), Delay: 60})
		g.selectedOutboundTCP.Store(nodeA)

		g.probeSelectedOutbound(context.Background())

		if nodeA.dialCalls.Load() != 2 {
			t.Fatalf("expected 2 dial calls (retry once), got %d", nodeA.dialCalls.Load())
		}
		if g.selectedOutboundTCP.Load() != nodeA || history.LoadURLTestHistory("a") == nil {
			t.Fatalf("expected nodeA to stay selected after single transient failure")
		}
	})

	t.Run("two consecutive failures evict and switch to backup", func(t *testing.T) {
		nodeA := &fakeOutbound{tag: "a", networks: []string{"tcp"}}
		nodeB := &fakeOutbound{tag: "b", networks: []string{"tcp"}}
		g, history, _ := newTestURLTestGroup(t, []adapter.Outbound{nodeA, nodeB}, 3*time.Minute, 30*time.Minute)
		g.link = srv.URL
		g.activeProbeRetry = 5 * time.Millisecond
		history.StoreURLTestHistory("a", &adapter.URLTestHistory{Time: time.Now(), Delay: 40})
		history.StoreURLTestHistory("b", &adapter.URLTestHistory{Time: time.Now(), Delay: 60})
		g.selectedOutboundTCP.Store(nodeA)

		g.probeSelectedOutbound(context.Background())

		if nodeA.dialCalls.Load() != 2 {
			t.Fatalf("expected 2 dial calls, got %d", nodeA.dialCalls.Load())
		}
		if history.LoadURLTestHistory("a") != nil {
			t.Fatal("expected failed nodeA history to be deleted")
		}
		if g.selectedOutboundTCP.Load() != nodeB {
			t.Fatalf("expected switch to nodeB, got %v", g.selectedOutboundTCP.Load())
		}
	})

	t.Run("last healthy node failing schedules all-down recheck", func(t *testing.T) {
		nodeA := &fakeOutbound{tag: "a", networks: []string{"tcp"}}
		g, history, _ := newTestURLTestGroup(t, []adapter.Outbound{nodeA}, 3*time.Minute, 30*time.Minute)
		g.link = srv.URL
		g.activeProbeRetry = 5 * time.Millisecond
		g.recheckDelayFn = func(int) time.Duration { return time.Hour }
		history.StoreURLTestHistory("a", &adapter.URLTestHistory{Time: time.Now(), Delay: 40})
		g.selectedOutboundTCP.Store(nodeA)

		g.probeSelectedOutbound(context.Background())

		g.recheckAccess.Lock()
		scheduled := g.recheckTimer != nil
		g.recheckAccess.Unlock()
		if !scheduled {
			t.Fatal("expected all-down recheck timer to be scheduled")
		}
	})

	t.Run("skips when checking paused or no history", func(t *testing.T) {
		nodeA := &fakeOutbound{tag: "a", networks: []string{"tcp"}}
		g, history, pauseMgr := newTestURLTestGroup(t, []adapter.Outbound{nodeA}, 3*time.Minute, 30*time.Minute)
		g.link = srv.URL
		g.activeProbeRetry = 5 * time.Millisecond
		g.selectedOutboundTCP.Store(nodeA)

		// No history
		g.probeSelectedOutbound(context.Background())

		history.StoreURLTestHistory("a", &adapter.URLTestHistory{Time: time.Now(), Delay: 40})

		// Full check running
		g.checking.Store(true)
		g.probeSelectedOutbound(context.Background())
		g.checking.Store(false)

		// Device paused
		pauseMgr.DevicePause()
		g.probeSelectedOutbound(context.Background())
		pauseMgr.DeviceWake()

		if nodeA.dialCalls.Load() != 0 {
			t.Fatalf("expected 0 dial calls when skipped, got %d", nodeA.dialCalls.Load())
		}
	})
}

func TestURLTestPendingForceCheck(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	node := &fakeOutbound{
		tag:      "n1",
		networks: []string{"tcp"},
		dialFn: func(ctx context.Context, attempt int32) (net.Conn, error) {
			if attempt == 1 {
				close(started)
				<-release
			}
			return nil, errors.New("dial fail")
		},
	}
	g, _, _ := newTestURLTestGroup(t, []adapter.Outbound{node}, 3*time.Minute, 30*time.Minute)
	g.recheckDelayFn = func(int) time.Duration { return time.Hour }

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		g.CheckOutbounds(context.Background(), false)
	}()

	<-started
	g.CheckOutbounds(context.Background(), true)
	close(release)
	<-firstDone

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if node.dialCalls.Load() >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if node.dialCalls.Load() != 2 {
		t.Fatalf("expected coalesced forced check to trigger 2nd dial, got %d", node.dialCalls.Load())
	}
}

func TestURLTestLastFullCheckStartTime(t *testing.T) {
	node := &fakeOutbound{
		tag:      "n1",
		networks: []string{"tcp"},
		dialFn: func(ctx context.Context, _ int32) (net.Conn, error) {
			select {
			case <-time.After(25 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return nil, errors.New("dial fail")
		},
	}
	g, _, _ := newTestURLTestGroup(t, []adapter.Outbound{node}, 3*time.Minute, 30*time.Minute)
	g.recheckDelayFn = func(int) time.Duration { return time.Hour }

	_, _ = g.urlTest(context.Background(), false)
	recorded := g.lastFullCheck.Load()
	if recorded.IsZero() {
		t.Fatal("expected lastFullCheck to be set after successful check")
	}
	if elapsed := time.Since(recorded); elapsed < 15*time.Millisecond {
		t.Fatalf("expected lastFullCheck to reflect start time (elapsed >= 15ms), got %v", elapsed)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = g.urlTest(canceledCtx, false)
	if got := g.lastFullCheck.Load(); !got.Equal(recorded) {
		t.Fatalf("expected canceled ctx not to overwrite lastFullCheck (got %v, want %v)", got, recorded)
	}
}
