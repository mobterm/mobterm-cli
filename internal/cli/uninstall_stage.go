//go:build darwin || linux

package cli

import "golang.org/x/sys/unix"

const purgeInPlace = false

func stagePurgeItem(fd int, from, to, stamp string, checkpoint bool) (string, error) {
	source, err := purgeStampAt(fd, from)
	if err != nil {
		return "", err
	}
	staged, err := purgeStampAt(fd, to)
	if err != nil {
		return "", err
	}
	switch {
	case source == "" && staged == "" && checkpoint:
		return "", nil
	case source == "" && staged == stamp:
		return to, nil
	case source == stamp && staged == "" && !checkpoint:
		if err := purgeRename(fd, from, to); err != nil {
			return "", err
		}
		if got, err := purgeStampAt(fd, to); err != nil || got != stamp {
			// Restore a raced-in entry only if its original name is free.
			_ = purgeRename(fd, to, from)
			return "", errPurgeChanged
		}
		return to, nil
	default:
		return "", errPurgeChanged
	}
}

func unlinkPurgeItem(fd int, name, stamp string) error {
	if got, err := purgeStampAt(fd, name); err != nil || got != stamp {
		return errPurgeChanged
	}
	return unix.Unlinkat(fd, name, 0)
}
