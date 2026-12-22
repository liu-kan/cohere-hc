package cluster

import (
	"net"
	"testing"
)

func mustCIDR(t *testing.T, s string) *net.IPNet {
	t.Helper()
	ip, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatal(err)
	}
	return &net.IPNet{IP: ip, Mask: n.Mask}
}

func TestDetectLocalBindIP(t *testing.T) {
	addrs := []net.Addr{
		mustCIDR(t, "127.0.0.1/8"),
		mustCIDR(t, "192.168.10.22/24"),
		mustCIDR(t, "10.0.5.12/16"),
		mustCIDR(t, "100.88.1.9/32"), // Tailscale typical /32 interface mask
	}

	// 1. Join LAN seed -> selects matching /24 LAN IP!
	if got := detectLocalBindIPWithAddrs("http://192.168.10.5:7420", addrs, nil); got != "192.168.10.22" {
		t.Fatalf("LAN CIDR match: got %s, want 192.168.10.22", got)
	}

	// 2. Join Tailscale seed -> matches local 100.64.0.0/10 IP even with /32 interface mask!
	if got := detectLocalBindIPWithAddrs("http://100.64.0.1:7420", addrs, nil); got != "100.88.1.9" {
		t.Fatalf("Tailscale CGNAT match: got %s, want 100.88.1.9", got)
	}

	// 3. Join routed subnet via kernel UDP probe fallback!
	probe := func(seed net.IP) net.IP {
		if seed.String() == "172.16.9.1" {
			return net.ParseIP("10.0.5.12")
		}
		return nil
	}
	if got := detectLocalBindIPWithAddrs("http://172.16.9.1:7420", addrs, probe); got != "10.0.5.12" {
		t.Fatalf("UDP route probe fallback: got %s, want 10.0.5.12", got)
	}

	// 4. Join loopback seed -> 127.0.0.1.
	if got := detectLocalBindIPWithAddrs("http://127.0.0.1:7420", addrs, nil); got != "127.0.0.1" {
		t.Fatalf("Loopback match: got %s, want 127.0.0.1", got)
	}

	// 5. Bootstrap with no joinURL -> prefers Tailscale IP over LAN IP.
	if got := detectLocalBindIPWithAddrs("", addrs, nil); got != "100.88.1.9" {
		t.Fatalf("Bootstrap Tailscale preference: got %s, want 100.88.1.9", got)
	}

	// 6. Bootstrap without Tailscale -> picks first RFC1918 private IP.
	lanOnly := []net.Addr{mustCIDR(t, "127.0.0.1/8"), mustCIDR(t, "192.168.10.22/24")}
	if got := detectLocalBindIPWithAddrs("", lanOnly, nil); got != "192.168.10.22" {
		t.Fatalf("Bootstrap RFC1918 fallback: got %s, want 192.168.10.22", got)
	}
}
