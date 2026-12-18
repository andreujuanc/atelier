package nofollow

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// openRegular opens base, in the directory open at dirfd, for reading if
// it is a regular file. It is opened by path only first (O_PATH: nothing
// is opened for reading and no driver runs), checked by fstat, and only a
// regular file is then reopened for reading, the same inode, through
// /proc/self/fd: nothing else is ever opened at all.
func openRegular(dirfd int, base, path string) (*os.File, error) {
	p, err := unix.Openat(dirfd, base, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, pathErr("open", path, err)
	}
	defer unix.Close(p)
	var st unix.Stat_t
	if err := unix.Fstat(p, &st); err != nil {
		return nil, pathErr("open", path, err)
	}
	// O_PATH|O_NOFOLLOW opens a symlink itself, not ELOOP: checkRegular
	// names it.
	if err := checkRegular(&st, path); err != nil {
		return nil, err
	}
	// No O_NOFOLLOW: the magic link is followed, to p's own inode.
	f, err := unix.Open("/proc/self/fd/"+strconv.Itoa(p), unix.O_RDONLY|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, pathErr("open", path, err)
	}
	return os.NewFile(uintptr(f), path), nil
}
