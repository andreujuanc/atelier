package sandbox

import (
	"fmt"
	"net/netip"
	"slices"
	"syscall"
	"testing"

	netroute "golang.org/x/net/route"
)

func TestRoutePrefix(t *testing.T) {
	v4 := func(a string) netroute.Addr { return &netroute.Inet4Addr{IP: netip.MustParseAddr(a).As4()} }
	v6 := func(a string) netroute.Addr { return &netroute.Inet6Addr{IP: netip.MustParseAddr(a).As16()} }
	msg := func(flags int, dst, mask netroute.Addr) *netroute.RouteMessage {
		addrs := make([]netroute.Addr, syscall.RTAX_MAX)
		addrs[syscall.RTAX_DST], addrs[syscall.RTAX_NETMASK] = dst, mask
		return &netroute.RouteMessage{Flags: flags, Addrs: addrs}
	}
	up := syscall.RTF_UP
	for _, c := range []struct {
		m    *netroute.RouteMessage
		want string // "": no route
	}{
		{msg(up|syscall.RTF_GATEWAY, v4("0.0.0.0"), v4("0.0.0.0")), "0.0.0.0/0"},
		{msg(up, v4("192.168.1.0"), v4("255.255.255.0")), "192.168.1.0/24"},
		{msg(up, v4("10.8.0.7"), v4("255.255.0.0")), "10.8.0.0/16"},
		{msg(up|syscall.RTF_HOST, v4("10.9.0.1"), nil), "10.9.0.1/32"},
		{msg(up, v4("172.20.0.1"), nil), "172.20.0.1/32"},
		{msg(up|syscall.RTF_HOST|syscall.RTF_LLINFO, v4("192.168.1.20"), nil), ""},
		{msg(up|syscall.RTF_HOST|syscall.RTF_WASCLONED, v4("10.1.2.3"), nil), ""},
		{msg(up, v6("fd7a:115c:a1e0::"), v6("ffff:ffff:ffff::")), "fd7a:115c:a1e0::/48"},
		{msg(up|syscall.RTF_GATEWAY, v6("::"), v6("::")), "::/0"},
		{msg(up, &netroute.LinkAddr{Index: 1}, nil), ""},
	} {
		p, ok := routePrefix(c.m)
		got := ""
		if ok {
			got = p.String()
		}
		if got != c.want {
			t.Errorf("routePrefix(flags %#x, %v/%v) = %q, want %q", c.m.Flags, c.m.Addrs[syscall.RTAX_DST], c.m.Addrs[syscall.RTAX_NETMASK], got, c.want)
		}
	}
}

// The machine's own table reads, and holds its loopback route.
func TestReadHostRoutes(t *testing.T) {
	routes, err := readHostRoutes()
	if err != nil {
		t.Fatal(err)
	}
	lo := netip.MustParseAddr("127.0.0.1")
	if !slices.ContainsFunc(routes, func(p netip.Prefix) bool { return p.Contains(lo) }) {
		t.Errorf("routes %s: none to %s", fmt.Sprint(routes), lo)
	}
}
