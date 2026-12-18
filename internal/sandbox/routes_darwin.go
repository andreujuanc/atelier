package sandbox

import (
	"net/netip"
	"syscall"

	netroute "golang.org/x/net/route"
)

// readHostRoutes reads the routing table of where the gate runs (the
// kernel's dump of it, sysctl NET_RT_DUMP). On macOS the daemon runs in a
// VM whose own routes are not seen here, but what the VM and its
// containers send to the LAN or through a VPN leaves through the Mac's
// routes: a subnet over one of them would capture that traffic all the
// same.
func readHostRoutes() ([]netip.Prefix, error) {
	rib, err := netroute.FetchRIB(syscall.AF_UNSPEC, netroute.RIBTypeRoute, 0)
	if err != nil {
		return nil, err
	}
	msgs, err := netroute.ParseRIB(netroute.RIBTypeRoute, rib)
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, m := range msgs {
		if rm, ok := m.(*netroute.RouteMessage); ok {
			if p, ok := routePrefix(rm); ok {
				out = append(out, p)
			}
		}
	}
	return out, nil
}

// routePrefix is the destination of an IPv4 or IPv6 route. Neighbour
// entries (ARP, NDP: RTF_LLINFO) and the host routes the kernel clones
// for the peers it talks to (RTF_WASCLONED) are a cache, not routes set
// up (Linux's main table holds neither): the network route they come from
// is listed itself. A route without a netmask is to a host.
func routePrefix(m *netroute.RouteMessage) (netip.Prefix, bool) {
	if m.Flags&(syscall.RTF_LLINFO|syscall.RTF_WASCLONED) != 0 || len(m.Addrs) <= syscall.RTAX_NETMASK {
		return netip.Prefix{}, false
	}
	var dst netip.Addr
	switch a := m.Addrs[syscall.RTAX_DST].(type) {
	case *netroute.Inet4Addr:
		dst = netip.AddrFrom4(a.IP)
	case *netroute.Inet6Addr:
		dst = netip.AddrFrom16(a.IP) // a link-local's zone is no part of it
	default:
		return netip.Prefix{}, false
	}
	n := dst.BitLen()
	if m.Flags&syscall.RTF_HOST == 0 {
		switch mask := m.Addrs[syscall.RTAX_NETMASK].(type) {
		case *netroute.Inet4Addr:
			n = maskBits(mask.IP[:])
		case *netroute.Inet6Addr:
			n = maskBits(mask.IP[:])
		}
	}
	if n > dst.BitLen() {
		return netip.Prefix{}, false
	}
	return netip.PrefixFrom(dst, n).Masked(), true
}

// maskBits is the length of a netmask: its leading one bits.
func maskBits(mask []byte) int {
	n := 0
	for _, b := range mask {
		for bit := byte(0x80); bit != 0 && b&bit != 0; bit >>= 1 {
			n++
		}
		if b != 0xff {
			break
		}
	}
	return n
}
