//go:build linux || darwin

package cli

import (
	"strings"

	"golang.org/x/sys/unix"
)

func configXattrNames(fd int) ([]string, error) {
	names := make([]byte, 64*1024)
	n, err := unix.Flistxattr(fd, names)
	if err != nil {
		return nil, err
	}
	return strings.Split(string(names[:n]), "\x00"), nil
}
