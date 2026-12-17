package nofollow

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// errReplaced is the error for a file swapped for another between its
// check and its open.
var errReplaced = errors.New("was replaced while being opened")

// openRegular opens base, in the directory open at dirfd, for reading if
// it is a regular file. macOS has no O_PATH to open an inode without
// opening it for reading, so base is checked by fstatat (a symlink is
// described, not followed) and opened only if it is a regular file, then
// checked again by fstat to be the same inode: one swapped in meanwhile is
// refused. The open itself follows no symlink (O_NOFOLLOW: ELOOP), and
// does not block on a FIFO swapped in (O_NONBLOCK) nor make a tty the
// controlling one (O_NOCTTY). A device swapped in within that window is
// opened (its driver's open runs) before it is refused; making a device
// node takes root on the host, which a task, whose files reach the host
// through the Docker VM's file sharing, does not have.
func openRegular(dirfd int, base, path string) (*os.File, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, pathErr("open", path, err)
	}
	if err := checkRegular(&st, path); err != nil {
		return nil, err
	}
	f, err := unix.Openat(dirfd, base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, pathErr("open", path, err)
	}
	var fst unix.Stat_t
	if err := unix.Fstat(f, &fst); err != nil {
		unix.Close(f)
		return nil, pathErr("open", path, err)
	}
	if err := checkRegular(&fst, path); err != nil {
		unix.Close(f)
		return nil, err
	}
	if fst.Dev != st.Dev || fst.Ino != st.Ino {
		unix.Close(f)
		return nil, &fs.PathError{Op: "open", Path: path, Err: errReplaced}
	}
	// Blocking again, as a file opened for reading is: os.File reads a
	// non-blocking descriptor through the poller.
	if err := setBlocking(f); err != nil {
		unix.Close(f)
		return nil, pathErr("open", path, err)
	}
	return os.NewFile(uintptr(f), path), nil
}

// setBlocking clears O_NONBLOCK on fd.
func setBlocking(fd int) error {
	fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		return err
	}
	_, err = unix.FcntlInt(uintptr(fd), unix.F_SETFL, fl&^unix.O_NONBLOCK)
	return err
}
