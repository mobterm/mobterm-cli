package cli

import (
	"strings"

	"golang.org/x/sys/unix"
)

func localRuntimeMachineID() string {
	id, err := unix.Sysctl("kern.hostuuid")
	if err != nil || strings.Trim(id, "0-") == "" {
		return ""
	}
	return id
}
