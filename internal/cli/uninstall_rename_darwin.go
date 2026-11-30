package cli

import "golang.org/x/sys/unix"

func purgeRename(fd int, from, to string) error {
	return unix.RenameatxNp(fd, from, fd, to, unix.RENAME_EXCL)
}
