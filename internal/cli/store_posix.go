//go:build darwin || linux

package cli

import "golang.org/x/sys/unix"

func installationFileVersion(st unix.Stat_t) string {
	return installationChangeTime(st)
}
