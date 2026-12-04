package dialer

import (
	"net"
	"syscall"
	"testing"

	C "github.com/sagernet/sing-box/constant"
)

func TestBuildTunnelListenConfig(t *testing.T) {
	t.Run("nil autoDetectBindFunc leaves control untouched", func(t *testing.T) {
		var baseCalled bool
		base := net.ListenConfig{
			Control: func(network, address string, c syscall.RawConn) error {
				baseCalled = true
				return nil
			},
		}
		got := buildTunnelListenConfig(base, nil, nil)
		if err := got.Control("udp6", "", nil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !baseCalled {
			t.Fatalf("expected base Control to be called")
		}
	})

	t.Run("appends autoDetectBindFunc without mutating base", func(t *testing.T) {
		base := net.ListenConfig{}
		var calls []string
		autoBind := func(network, address string, c syscall.RawConn) error {
			calls = append(calls, network+"|"+address)
			return nil
		}

		got := buildTunnelListenConfig(base, autoBind, nil)
		if base.Control != nil {
			t.Fatalf("expected base ListenConfig.Control to remain nil")
		}
		if got.Control == nil {
			t.Fatalf("expected tunnel ListenConfig.Control to be set")
		}

		if err := got.Control("udp6", "", nil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if C.IsDarwin {
			if len(calls) != 2 || calls[0] != "udp6|" || calls[1] != "udp4|" {
				t.Fatalf("expected Darwin dual-stack calls [udp6| udp4|], got %v", calls)
			}
		} else {
			if len(calls) != 1 || calls[0] != "udp6|" {
				t.Fatalf("expected calls [udp6|], got %v", calls)
			}
		}
	})
}
