package sandbox

import (
	"encoding/binary"
	"os"
	"slices"
	"testing"
)

func TestParseProcArgs2(t *testing.T) {
	args3 := func(s string) []byte { return append(binary.NativeEndian.AppendUint32(nil, 3), s...) }
	b := args3("/usr/local/bin/atl\x00\x00\x00\x00atl\x00gate\x00t1\x00HOME=/Users/u\x00")
	if args, err := parseProcArgs2(b); err != nil || !slices.Equal(args, []string{"atl", "gate", "t1"}) {
		t.Errorf("parseProcArgs2 = %q, %v", args, err)
	}
	for _, b := range [][]byte{nil, args3(""), args3("/bin/atl"), args3("/bin/atl\x00atl\x00gate")} {
		if args, err := parseProcArgs2(b); err == nil {
			t.Errorf("parseProcArgs2(%q) = %q, want an error", b, args)
		}
	}
}

// This process's own arguments read back.
func TestProcArgs(t *testing.T) {
	if args, err := procArgs(os.Getpid()); err != nil || !slices.Equal(args, os.Args) {
		t.Errorf("procArgs(self) = %q, %v; want %q", args, err, os.Args)
	}
}
