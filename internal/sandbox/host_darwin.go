package sandbox

import (
	"bytes"
	"encoding/binary"
	"errors"

	"golang.org/x/sys/unix"
)

// MaxSocketPath is the longest unix socket path macOS accepts (sun_path
// holds 104 bytes including the final NUL).
const MaxSocketPath = 103

// procArgs is the argument list (argv) process pid runs with, from sysctl
// kern.procargs2 (a process of this user's only).
func procArgs(pid int) ([]string, error) {
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, err
	}
	return parseProcArgs2(b)
}

// parseProcArgs2 reads kern.procargs2's layout: argc (a native int32),
// the executable's path, NUL padding, then argc NUL-terminated arguments
// (the environment follows). As ps does, the first argument starts at the
// first byte that is not padding: an empty argv[0] is not told apart.
func parseProcArgs2(b []byte) ([]string, error) {
	bad := errors.New("unreadable kern.procargs2")
	if len(b) < 4 {
		return nil, bad
	}
	argc := int(int32(binary.NativeEndian.Uint32(b)))
	b = b[4:]
	i := bytes.IndexByte(b, 0)
	if i < 0 || argc < 0 {
		return nil, bad
	}
	b = bytes.TrimLeft(b[i:], "\x00")
	args := make([]string, 0, min(argc, len(b)))
	for range argc {
		i := bytes.IndexByte(b, 0)
		if i < 0 {
			return nil, bad
		}
		args = append(args, string(b[:i]))
		b = b[i+1:]
	}
	return args, nil
}
