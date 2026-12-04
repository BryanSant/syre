package controller

import (
	"net"
	"net/netip"
	"net/url"
	"strings"
)

// ReachableCandidate is one base URL a remote device can use to reach this hub.
type ReachableCandidate struct {
	Kind           string `json:"kind"`            // "public_url", "request", "lan", "tailscale", "public_ip"
	Label          string `json:"label"`           // human-friendly label, e.g. "LAN (192.168.1.42)"
	BaseURL        string `json:"base_url"`        // e.g. "http://192.168.1.42:8420"
	InsecurePublic bool   `json:"insecure_public"` // true when cleartext http:// targets a public internet address
}

type ifaceAddr struct {
	Name string
	Addr netip.Addr
}

// hostAddrsFn and defaultRouteFn are overridden in tests.
var (
	hostAddrsFn    = namedInterfaceAddrs
	defaultRouteFn = defaultRouteIPv4
)

var tailscaleRange = netip.MustParsePrefix("100.64.0.0/10")

// BestBaseURL returns the URL other devices should use to reach a hub listening on
// listenAddr: publicURL when set; otherwise the listen address itself when it names
// a specific host, or (for a wildcard listener) this machine's best reachable address,
// preferring default-route private LAN, then Tailscale (100.64.0.0/10), then public IPv4.
// loopbackOnly reports a listener only this machine can reach.
func BestBaseURL(listenAddr, publicURL string) (base string, loopbackOnly bool) {
	cands, lo := ReachableCandidates(listenAddr, publicURL, "")
	if len(cands) > 0 {
		return cands[0].BaseURL, lo
	}
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		host, port = listenAddr, "8420"
	}
	if host == "localhost" {
		return "http://localhost:" + port, true
	}
	return "http://127.0.0.1:" + port, true
}

// ReachableCandidates enumerates all non-loopback URLs a remote device could use to
// reach a hub listening on listenAddr, ordered from most likely to work to least.
// loopbackOnly is true when no non-loopback route (public_url, non-loopback request host,
// or non-loopback listener) exists.
func ReachableCandidates(listenAddr, publicURL, requestBaseURL string) (candidates []ReachableCandidate, loopbackOnly bool) {
	return reachableCandidatesWith(listenAddr, publicURL, requestBaseURL, hostAddrsFn(), defaultRouteFn())
}

func reachableCandidatesWith(listenAddr, publicURL, requestBaseURL string, ifaces []ifaceAddr, defRoute netip.Addr) ([]ReachableCandidate, bool) {
	seen := make(map[string]struct{})
	var out []ReachableCandidate
	add := func(kind, label, raw string) {
		raw = strings.TrimRight(strings.TrimSpace(raw), "/")
		if raw == "" {
			return
		}
		if _, dup := seen[raw]; dup {
			return
		}
		seen[raw] = struct{}{}
		out = append(out, ReachableCandidate{
			Kind:           kind,
			Label:          label,
			BaseURL:        raw,
			InsecurePublic: IsInsecurePublicURL(raw),
		})
	}

	if u := strings.TrimRight(strings.TrimSpace(publicURL), "/"); u != "" {
		add("public_url", "Public URL ("+hostOfURL(u)+")", u)
	}
	if u := strings.TrimRight(strings.TrimSpace(requestBaseURL), "/"); u != "" {
		add("request", "Current URL ("+hostOfURL(u)+")", u)
	}

	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		host, port = listenAddr, "8420"
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")

	// Loopback-only listener: reachable remotely only if public_url or a reverse proxy
	// (requestBaseURL) is in front of it.
	if strings.EqualFold(host, "localhost") {
		return out, len(out) == 0
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if ip.IsLoopback() {
			return out, len(out) == 0
		}
		if !ip.IsUnspecified() {
			kind, label := classifyAddr(ip)
			add(kind, label, "http://"+net.JoinHostPort(ip.String(), port))
			return out, false
		}
	} else if host != "" {
		// Explicit non-IP hostname in listenAddr.
		add("lan", host, "http://"+net.JoinHostPort(host, port))
		return out, false
	}

	// Wildcard listener (":8420", "0.0.0.0:8420", "[::]:8420"): enumerate host interfaces.
	picked := rankInterfaceCandidates(ifaces, defRoute)
	for _, a := range picked {
		kind, label := classifyAddr(a)
		add(kind, label, "http://"+net.JoinHostPort(a.String(), port))
	}
	return out, len(out) == 0
}

func classifyAddr(a netip.Addr) (kind, label string) {
	switch {
	case a.Is4() && tailscaleRange.Contains(a):
		return "tailscale", "Tailscale (" + a.String() + ")"
	case a.IsPrivate():
		return "lan", "LAN (" + a.String() + ")"
	case isPublicRoutableAddr(a):
		return "public_ip", "Public IP (" + a.String() + ")"
	default:
		return "lan", a.String()
	}
}

func hostOfURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	return u.Host
}

// isPublicRoutableAddr reports whether a is a globally routable internet IP (not loopback,
// private RFC1918/ULA, link-local, multicast, unspecified, or Tailscale CGNAT).
func isPublicRoutableAddr(a netip.Addr) bool {
	if !a.IsValid() {
		return false
	}
	a = a.Unmap()
	return !a.IsLoopback() &&
		!a.IsPrivate() &&
		!a.IsLinkLocalUnicast() &&
		!a.IsLinkLocalMulticast() &&
		!a.IsMulticast() &&
		!a.IsUnspecified() &&
		!(a.Is4() && tailscaleRange.Contains(a))
}

// IsInsecurePublicURL reports whether rawURL uses cleartext HTTP against a public
// internet IP or public domain name (not localhost, private LAN, or Tailscale).
func IsInsecurePublicURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(u.Scheme, "http") {
		return false
	}
	host := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
	if host == "" || host == "localhost" {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return isPublicRoutableAddr(ip)
	}
	// Local/internal DNS suffixes and single-label LAN hostnames are not public internet.
	if !strings.Contains(host, ".") {
		return false
	}
	for _, sfx := range []string{".local", ".lan", ".home", ".home.arpa", ".internal", ".localhost", ".ts.net"} {
		if strings.HasSuffix(host, sfx) {
			return false
		}
	}
	return true
}

// isVirtualInterfaceName reports whether an OS network interface name looks like a local
// hypervisor, container, or bridge adapter (Docker, WSL, Hyper-V, VirtualBox, VMware).
func isVirtualInterfaceName(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	if low == "" {
		return false
	}
	// Never filter Tailscale adapters.
	if strings.Contains(low, "tailscale") || strings.HasPrefix(low, "ts") {
		return false
	}
	for _, pat := range []string{
		"vethernet", "wsl", "hyper-v", "default switch",
		"docker", "podman", "veth", "virbr", "vboxnet", "vmnet", "vmware",
		"cni", "flannel", "calico", "cilium", "kube",
	} {
		if strings.Contains(low, pat) {
			return true
		}
	}
	if strings.HasPrefix(low, "br-") {
		return true
	}
	return false
}

// rankInterfaceCandidates returns the best distinct candidate IPs from ifaces,
// prioritizing default-route IPv4, non-virtual LAN IPv4, Tailscale IPv4, non-virtual
// public IPv4, and falling back to virtual/IPv6 only when no better address exists.
func rankInterfaceCandidates(ifaces []ifaceAddr, defRoute netip.Addr) []netip.Addr {
	var (
		lanPrimary netip.Addr
		lanVirt    netip.Addr
		tsAddr     netip.Addr
		pubPrimary netip.Addr
		ipv6Addr   netip.Addr
	)
	defRoute = defRoute.Unmap()
	if defRoute.IsValid() && defRoute.Is4() && !defRoute.IsLoopback() && !defRoute.IsLinkLocalUnicast() && !defRoute.IsUnspecified() {
		switch {
		case tailscaleRange.Contains(defRoute):
			tsAddr = defRoute
		case defRoute.IsPrivate():
			lanPrimary = defRoute
		case isPublicRoutableAddr(defRoute):
			pubPrimary = defRoute
		}
	}

	for _, ia := range ifaces {
		a := ia.Addr.Unmap()
		if !a.IsValid() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsUnspecified() || a.IsMulticast() {
			continue
		}
		if a.Is4() && tailscaleRange.Contains(a) {
			if !tsAddr.IsValid() {
				tsAddr = a
			}
			continue
		}
		virt := isVirtualInterfaceName(ia.Name)
		if a.Is4() && a.IsPrivate() {
			if !virt {
				if !lanPrimary.IsValid() {
					lanPrimary = a
				}
			} else if !lanVirt.IsValid() {
				lanVirt = a
			}
			continue
		}
		if a.Is4() && isPublicRoutableAddr(a) {
			if !virt && !pubPrimary.IsValid() {
				pubPrimary = a
			}
			continue
		}
		if a.Is6() && !virt && !ipv6Addr.IsValid() {
			ipv6Addr = a
		}
	}

	var out []netip.Addr
	appendIfValid := func(a netip.Addr) {
		if !a.IsValid() {
			return
		}
		for _, existing := range out {
			if existing == a {
				return
			}
		}
		out = append(out, a)
	}

	// Order: primary LAN (or default-route public IP if no LAN), Tailscale, public IP,
	// falling back to virtual LAN or IPv6 only when no real IPv4 address exists.
	appendIfValid(lanPrimary)
	appendIfValid(tsAddr)
	appendIfValid(pubPrimary)
	if len(out) == 0 {
		appendIfValid(lanVirt)
		appendIfValid(ipv6Addr)
	}
	return out
}

// namedInterfaceAddrs lists the addresses of this machine's up, non-loopback interfaces.
func namedInterfaceAddrs() []ifaceAddr {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []ifaceAddr
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if pfx, err := netip.ParsePrefix(a.String()); err == nil {
				out = append(out, ifaceAddr{Name: ifc.Name, Addr: pfx.Addr().Unmap()})
			}
		}
	}
	return out
}

// defaultRouteIPv4 asks the OS routing table for the primary outbound IPv4 address
// without sending any network packets.
func defaultRouteIPv4() netip.Addr {
	conn, err := net.Dial("udp4", "1.1.1.1:80")
	if err != nil {
		return netip.Addr{}
	}
	defer conn.Close()
	if ua, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		return ua.AddrPort().Addr().Unmap()
	}
	return netip.Addr{}
}
