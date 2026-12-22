package cluster

import (
	"net"
	"net/url"
	"strings"
)

var tailscaleCGNAT = func() *net.IPNet {
	_, n, _ := net.ParseCIDR("100.64.0.0/10")
	return n
}()

// DetectLocalBindIP selects the best local IPv4 address for cluster --listen / --raft-addr
// when the user did not specify one explicitly.
//
// Resolution priority:
//  1. If joinURL is set:
//     a) If seed IP is loopback -> 127.0.0.1
//     b) Local interface whose CIDR directly contains seed IP (e.g. LAN /24, VPN /10)
//     c) If seed IP is in Tailscale CGNAT (100.64.0.0/10) -> local interface IP in 100.64.0.0/10 (handles /32 utun/tailscale0)
//     d) OS routing table probe via UDP dial to seed IP (exact egress IP chosen by kernel)
//  2. If no joinURL (e.g. --bootstrap):
//     a) First local interface IP in Tailscale CGNAT (100.64.0.0/10)
//     b) First non-loopback private IPv4 (RFC1918)
//     c) Fallback 127.0.0.1
func DetectLocalBindIP(joinURL string) string {
	addrs, _ := net.InterfaceAddrs()
	return detectLocalBindIPWithAddrs(joinURL, addrs, udpRouteProbe)
}

func detectLocalBindIPWithAddrs(joinURL string, addrs []net.Addr, routeProbe func(net.IP) net.IP) string {
	var localNets []*net.IPNet
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil {
			continue
		}
		if v4 := ipNet.IP.To4(); v4 != nil {
			localNets = append(localNets, &net.IPNet{IP: v4, Mask: ipNet.Mask})
		}
	}

	if seedIP := parseSeedIP(joinURL); seedIP != nil {
		if seedIP.IsLoopback() {
			return "127.0.0.1"
		}
		// 1. Direct CIDR containment match (most specific prefix wins).
		bestOnes := -1
		var bestIP net.IP
		for _, n := range localNets {
			if n.IP.IsLoopback() {
				continue
			}
			if n.Contains(seedIP) {
				ones, _ := n.Mask.Size()
				if ones > bestOnes {
					bestOnes = ones
					bestIP = n.IP
				}
			}
		}
		if bestIP != nil {
			return bestIP.String()
		}

		// 2. Tailscale CGNAT (100.64.0.0/10) match even when tailscale0/utun uses /32 netmask.
		if tailscaleCGNAT.Contains(seedIP) {
			for _, n := range localNets {
				if !n.IP.IsLoopback() && tailscaleCGNAT.Contains(n.IP) {
					return n.IP.String()
				}
			}
		}

		// 3. OS routing table probe (handles arbitrary multi-hop VPN/VLAN routes).
		if routeProbe != nil {
			if routed := routeProbe(seedIP); routed != nil {
				if v4 := routed.To4(); v4 != nil && !v4.IsUnspecified() {
					return v4.String()
				}
			}
		}
	}

	// Bootstrap / fallback: prefer local Tailscale IP -> RFC1918 private IPv4 -> loopback.
	for _, n := range localNets {
		if !n.IP.IsLoopback() && tailscaleCGNAT.Contains(n.IP) {
			return n.IP.String()
		}
	}
	for _, n := range localNets {
		if !n.IP.IsLoopback() && n.IP.IsPrivate() {
			return n.IP.String()
		}
	}
	return "127.0.0.1"
}

func parseSeedIP(rawURL string) net.IP {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	host := rawURL
	if strings.Contains(rawURL, "://") {
		if u, err := url.Parse(rawURL); err == nil {
			host = u.Hostname()
		}
	} else if h, _, err := net.SplitHostPort(rawURL); err == nil {
		host = h
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.To4()
	}
	if ips, err := net.LookupIP(host); err == nil {
		for _, ip := range ips {
			if v4 := ip.To4(); v4 != nil {
				return v4
			}
		}
	}
	return nil
}

func udpRouteProbe(seedIP net.IP) net.IP {
	conn, err := net.Dial("udp4", net.JoinHostPort(seedIP.String(), "7420"))
	if err != nil {
		return nil
	}
	defer conn.Close()
	if ua, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		return ua.IP
	}
	return nil
}
