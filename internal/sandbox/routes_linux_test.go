package sandbox

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"testing"
)

func TestParseRoutes(t *testing.T) {
	// The kernel prints each address as a number in the host's byte order.
	hex := func(a string) string {
		b := netip.MustParseAddr(a).As4()
		return fmt.Sprintf("%08X", binary.NativeEndian.Uint32(b[:]))
	}
	v4 := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"eth0\t00000000\t" + hex("192.168.1.1") + "\t0003\t0\t0\t100\t00000000\t0\t0\t0\n" +
		"eth0\t" + hex("192.168.1.0") + "\t00000000\t0001\t0\t0\t100\t" + hex("255.255.255.0") + "\t0\t0\t0\n" +
		"docker0\t" + hex("172.17.0.0") + "\t00000000\t0001\t0\t0\t0\t" + hex("255.255.0.0") + "\t0\t0\t0\n"
	v6 := "fd7a115ca1e000000000000000000000 30 00000000000000000000000000000000 00 00000000000000000000000000000000 00000400 00000001 00000000 00000001 tailscale0\n" +
		"00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000400 00000001 00000000 00000003 eth0\n"
	got, err := parseRoutes(v4, v6)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"0.0.0.0/0", "192.168.1.0/24", "172.17.0.0/16", "fd7a:115c:a1e0::/48", "::/0"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("routes = %v, want %v", got, want)
	}
	if _, err := parseRoutes("Iface\tDestination\nbad", ""); err == nil {
		t.Error("an unreadable route table parsed")
	}
}
