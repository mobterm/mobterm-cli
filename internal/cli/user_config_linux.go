package cli

import (
	"errors"
	"golang.org/x/sys/unix"
)

// The group mode mask includes named POSIX ACL grants on Linux.
func userConfigLinkParent(path string) error { return nil }
func userConfigPrivateStage(fd int) error    { return nil }
func userConfigDirPermissions(fd int) error  { return nil }

func preserveConfigPlatformAttributes(src, dst int) error {
	a, err := unix.IoctlGetInt(src, unix.FS_IOC_GETFLAGS)
	if errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EOPNOTSUPP) {
		return nil
	}
	if err != nil {
		return err
	}
	b, err := unix.IoctlGetInt(dst, unix.FS_IOC_GETFLAGS)
	if err != nil {
		return err
	}
	if a != b {
		return errors.New("file has non-inherited filesystem flags")
	}
	return nil
}
