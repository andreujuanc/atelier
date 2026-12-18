package nofollow

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// What is not a regular file is refused without being opened itself (its
// driver's open would run for a device): no IN_OPEN event fires for it.
func TestOpenFileDoesNotOpenANonRegularFile(t *testing.T) {
	d, root, _, _ := setup(t)
	must(t, syscall.Mkfifo(filepath.Join(root, "fifo"), 0o644))
	ino, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	must(t, err)
	defer unix.Close(ino)
	_, err = unix.InotifyAddWatch(ino, root, unix.IN_OPEN)
	must(t, err)
	if _, err := d.ReadFile("fifo", 100); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("ReadFile(fifo) = %v, want ErrNotRegular", err)
	}
	if _, err := d.ReadFile("sub/f", 100); err != nil {
		t.Fatalf("ReadFile(sub/f) = %v", err)
	}
	// IN_OPEN events in root: "sub" (walked to), never "fifo".
	var opened []string
	buf := make([]byte, 4096)
	n, err := unix.Read(ino, buf)
	if err != nil && !errors.Is(err, unix.EAGAIN) {
		t.Fatal(err)
	}
	for off := 0; off+unix.SizeofInotifyEvent <= n; {
		ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
		name := buf[off+unix.SizeofInotifyEvent : off+unix.SizeofInotifyEvent+int(ev.Len)]
		opened = append(opened, strings.TrimRight(string(name), "\x00"))
		off += unix.SizeofInotifyEvent + int(ev.Len)
	}
	if !slices.Contains(opened, "sub") {
		t.Fatalf("IN_OPEN events %q lack sub: the watch does not work", opened)
	}
	if slices.Contains(opened, "fifo") {
		t.Errorf("IN_OPEN events %q: the FIFO was opened", opened)
	}
}
