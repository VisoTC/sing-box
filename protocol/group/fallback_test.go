package group

import (
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type fallbackTestMember struct {
	outbound.Adapter
	N.Dialer
}

func TestFallbackPriorityAndHysteresis(t *testing.T) {
	g := &Fallback{tags: []string{"HK", "TW", "US"}, failures: 2, recoveries: 2}
	for i, tag := range g.tags {
		networks := []string{N.NetworkTCP}
		if i > 0 {
			networks = append(networks, N.NetworkUDP)
		}
		g.members = append(g.members, &fallbackTestMember{Adapter: outbound.NewAdapter("test", tag, networks, nil)})
		g.status.Candidates = append(g.status.Candidates, FallbackCandidate{Tag: tag})
	}
	for step, r := range []struct {
		hk, tw, us  time.Duration
		tag, reason string
	}{
		{55, 3, 1, "HK", "initial"}, {0, 2, 1, "HK", "initial"}, {30, 2, 1, "HK", "initial"},
		{0, 2, 1, "HK", "initial"}, {0, 2, 1, "TW", "failover"}, {20, 0, 1, "TW", "failover"},
		{0, 0, 1, "US", "failover"}, {0, 0, 0, "US", "failover"}, {0, 0, 0, "", "unavailable"},
		{0, 0, 1, "", "unavailable"}, {0, 1, 1, "US", "recovered"}, {15, 1, 1, "TW", "recovered"}, {15, 1, 1, "HK", "recovered"},
	} {
		g.record([]time.Duration{r.hk * time.Millisecond, r.tw * time.Millisecond, r.us * time.Millisecond}, time.Now())
		status := g.Status()
		if status.Selected != r.tag || status.Reason != r.reason {
			t.Fatalf("step %d: %+v", step, status)
		}
		if got := RealTag(g, N.NetworkTCP); got != r.tag {
			t.Fatalf("step %d: TCP selected %q, want %q", step, got, r.tag)
		}
		if step == 0 && RealTag(g, N.NetworkUDP) != "TW" {
			t.Fatal("UDP must skip the TCP-only primary")
		}
		if r.tag == "" {
			if _, err := g.DialContext(t.Context(), "tcp", metadata.Socksaddr{}); err != errFallbackDown {
				t.Fatalf("TCP returned %v", err)
			}
			if _, err := g.ListenPacket(t.Context(), metadata.Socksaddr{}); err != errFallbackDown {
				t.Fatalf("UDP returned %v", err)
			}
		}
	}
}
