package cas

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func reflink(dst, src *os.File) error {
	switch err := unix.IoctlFileClone(int(dst.Fd()), int(src.Fd())); err {
	case unix.EOPNOTSUPP, unix.EXDEV, unix.EINVAL, unix.ENOTTY, unix.ENOSYS:
		return errors.ErrUnsupported
	default:
		return err
	}
}
