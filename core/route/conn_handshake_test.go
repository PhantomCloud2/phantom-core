package route

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/urltest"
	"github.com/sagernet/sing-box/log"
	M "github.com/sagernet/sing/common/metadata"
)

type fakeConn struct {
	readData      []byte
	readErr       error
	readDone      bool
	writeErr      error
	needHandshake bool
	closed        atomic.Bool
}

func (c *fakeConn) Read(p []byte) (int, error) {
	if c.readDone {
		return 0, io.EOF
	}
	c.readDone = true
	if c.readErr != nil {
		return 0, c.readErr
	}
	if len(c.readData) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.readData)
	return n, nil
}

func (c *fakeConn) Write(p []byte) (int, error) {
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	return len(p), nil
}

func (c *fakeConn) Close() error                       { c.closed.Store(true); return nil }
func (c *fakeConn) LocalAddr() net.Addr                { return &net.TCPAddr{} }
func (c *fakeConn) RemoteAddr() net.Addr               { return &net.TCPAddr{} }
func (c *fakeConn) SetDeadline(t time.Time) error      { return nil }
func (c *fakeConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *fakeConn) SetWriteDeadline(t time.Time) error { return nil }
func (c *fakeConn) NeedHandshakeForWrite() bool        { return c.needHandshake }

type fakeLeafOutbound struct{ tag string }

func (f *fakeLeafOutbound) Type() string           { return "fake" }
func (f *fakeLeafOutbound) Tag() string            { return f.tag }
func (f *fakeLeafOutbound) Network() []string      { return []string{"tcp"} }
func (f *fakeLeafOutbound) Dependencies() []string { return nil }
func (f *fakeLeafOutbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	return nil, errors.New("unused")
}
func (f *fakeLeafOutbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, errors.New("unused")
}

type fakeURLTestGroup struct {
	tag          string
	performCalls atomic.Int32
}

func (g *fakeURLTestGroup) Type() string           { return "urltest" }
func (g *fakeURLTestGroup) Tag() string            { return g.tag }
func (g *fakeURLTestGroup) Network() []string      { return []string{"tcp"} }
func (g *fakeURLTestGroup) Dependencies() []string { return nil }
func (g *fakeURLTestGroup) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	return nil, errors.New("unused")
}
func (g *fakeURLTestGroup) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, errors.New("unused")
}
func (g *fakeURLTestGroup) All() []string                            { return nil }
func (g *fakeURLTestGroup) Selected(network string) adapter.Outbound { return nil }
func (g *fakeURLTestGroup) AttachConnection(closer io.Closer) func() { return func() {} }
func (g *fakeURLTestGroup) URLTest(ctx context.Context) (map[string]uint16, error) {
	return nil, nil
}
func (g *fakeURLTestGroup) PerformUpdateCheck() { g.performCalls.Add(1) }

func TestKickWriteHandshakeFailureReportsURLTest(t *testing.T) {
	tests := []struct {
		name           string
		source         *fakeConn
		destination    *fakeConn
		direction      bool
		withURLTest    bool
		wantDeleted    bool
		wantPerformCnt int32
	}{
		{
			name:           "outbound write payload failure triggers eviction",
			source:         &fakeConn{readData: []byte("hello")},
			destination:    &fakeConn{needHandshake: true, writeErr: errors.New("broken pipe")},
			direction:      false,
			withURLTest:    true,
			wantDeleted:    true,
			wantPerformCnt: 1,
		},
		{
			name:           "outbound write nil payload failure triggers eviction",
			source:         &fakeConn{},
			destination:    &fakeConn{needHandshake: true, writeErr: errors.New("connection reset")},
			direction:      false,
			withURLTest:    true,
			wantDeleted:    true,
			wantPerformCnt: 1,
		},
		{
			name:           "inbound read failure does not evict",
			source:         &fakeConn{readErr: errors.New("local read error")},
			destination:    &fakeConn{needHandshake: true, writeErr: errors.New("should not be called")},
			direction:      false,
			withURLTest:    true,
			wantDeleted:    false,
			wantPerformCnt: 0,
		},
		{
			name:           "outbound write ErrClosed does not evict",
			source:         &fakeConn{readData: []byte("hello")},
			destination:    &fakeConn{needHandshake: true, writeErr: net.ErrClosed},
			direction:      false,
			withURLTest:    true,
			wantDeleted:    false,
			wantPerformCnt: 0,
		},
		{
			name:           "outbound write context.Canceled does not evict",
			source:         &fakeConn{readData: []byte("hello")},
			destination:    &fakeConn{needHandshake: true, writeErr: context.Canceled},
			direction:      false,
			withURLTest:    true,
			wantDeleted:    false,
			wantPerformCnt: 0,
		},
		{
			name:           "download direction write failure does not evict",
			source:         &fakeConn{readData: []byte("resp")},
			destination:    &fakeConn{needHandshake: true, writeErr: errors.New("client closed")},
			direction:      true,
			withURLTest:    true,
			wantDeleted:    false,
			wantPerformCnt: 0,
		},
		{
			name:           "manual node without urltest group does not evict",
			source:         &fakeConn{readData: []byte("hello")},
			destination:    &fakeConn{needHandshake: true, writeErr: errors.New("broken pipe")},
			direction:      false,
			withURLTest:    false,
			wantDeleted:    false,
			wantPerformCnt: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			history := urltest.NewHistoryStorage()
			history.StoreURLTestHistory("node-a", &adapter.URLTestHistory{Time: time.Now(), Delay: 40})
			mgr := &ConnectionManager{
				logger:         log.NewNOPFactory().Logger(),
				urlTestHistory: history,
			}
			leaf := &fakeLeafOutbound{tag: "node-a"}
			grp := &fakeURLTestGroup{tag: "auto"}
			chain := []adapter.Outbound{leaf}
			if tc.withURLTest {
				chain = []adapter.Outbound{grp, leaf}
			}
			metadata := adapter.InboundContext{OutboundChain: chain}
			ctx := adapter.WithContext(context.Background(), &metadata)

			var done atomic.Bool
			closed, _ := mgr.kickWriteHandshake(ctx, tc.source, tc.destination, true, tc.direction, &done, nil)
			if !closed {
				t.Fatal("expected kickWriteHandshake to close connection on failure")
			}

			if gotDeleted := history.LoadURLTestHistory("node-a") == nil; gotDeleted != tc.wantDeleted {
				t.Fatalf("history deleted = %v, want %v", gotDeleted, tc.wantDeleted)
			}
			if got := grp.performCalls.Load(); got != tc.wantPerformCnt {
				t.Fatalf("PerformUpdateCheck calls = %d, want %d", got, tc.wantPerformCnt)
			}
		})
	}
}
