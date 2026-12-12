package cli

import (
	"os"

	"golang.org/x/sys/unix"
)

func publishPullExclusive(tmp, dest string) error {
	err := unix.RenamexNp(tmp, dest, unix.RENAME_EXCL)
	if err == unix.ENOTSUP || err == unix.EOPNOTSUPP {
		return os.Link(tmp, dest)
	}
	return err
}
