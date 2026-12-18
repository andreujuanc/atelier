package sandbox

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"net/netip"
	"os"
	"strconv"
	"strings"
)

// readHostRoutes reads the routes of the main table of where the gate runs
// from /proc (IPv6 ones only if the host has IPv6).
func readHostRoutes() ([]netip.Prefix, error) {
	v4, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return nil, err
	}
	v6, err := os.ReadFile("/proc/net/ipv6_route")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return parseRoutes(string(v4), string(v6))
}

// parseRoutes reads the destinations of /proc/net/route (v4: a header line,
// then destination and mask as little-endian hex in the 2nd and 8th
// columns) and /proc/net/ipv6_route (v6: destination as hex and its prefix
// length in hex in the first two).
func parseRoutes(v4, v6 string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	bad := func(line string) error { return fmt.Errorf("unreadable route %q", line) }
	for i, line := range strings.Split(v4, "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) == 0 {
			continue
		}
		if len(f) < 8 {
			return nil, bad(line)
		}
		dst, err1 := strconv.ParseUint(f[1], 16, 32)
		mask, err2 := strconv.ParseUint(f[7], 16, 32)
		if err1 != nil || err2 != nil {
			return nil, bad(line)
		}
		// The kernel prints the addresses as numbers in the host's byte
		// order.
		var a [4]byte
		binary.NativeEndian.PutUint32(a[:], uint32(dst))
		out = append(out, netip.PrefixFrom(netip.AddrFrom4(a), bits.OnesCount32(uint32(mask))).Masked())
	}
	for _, line := range strings.Split(v6, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) < 2 || len(f[0]) != 32 {
			return nil, bad(line)
		}
		n, err := strconv.ParseUint(f[1], 16, 8)
		if err != nil || n > 128 {
			return nil, bad(line)
		}
		var b [16]byte
		for i := range b {
			v, err := strconv.ParseUint(f[0][2*i:2*i+2], 16, 8)
			if err != nil {
				return nil, bad(line)
			}
			b[i] = byte(v)
		}
		out = append(out, netip.PrefixFrom(netip.AddrFrom16(b), int(n)).Masked())
	}
	return out, nil
}
