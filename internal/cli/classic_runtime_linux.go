package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Linux appends " (deleted)" when a package update unlinks a running binary.
// Keep probing the procfs handle, which still resolves to the original image.
func linuxProcessImageName(pid int) (string, error) {
	name, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	return strings.TrimSuffix(name, " (deleted)"), err
}

func classicProcessImage(_ context.Context, pid int, matches func(string) bool) (string, error) {
	image := fmt.Sprintf("/proc/%d/exe", pid)
	name, err := linuxProcessImageName(pid)
	if err != nil || !matches(name) {
		return "", errors.New("agent_host_unverified")
	}
	return image, nil
}
