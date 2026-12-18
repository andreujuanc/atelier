package sandbox

import (
	"os"
	"strconv"
	"strings"
)

// MaxSocketPath is the longest unix socket path Linux accepts (sun_path
// holds 108 bytes including the final NUL).
const MaxSocketPath = 107

// procArgs is the argument list (argv) process pid runs with, from
// /proc/<pid>/cmdline.
func procArgs(pid int) ([]string, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00"), nil
}
