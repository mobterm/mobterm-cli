package cli

import (
	"os"
	"strings"
)

func localRuntimeMachineID() string {
	data, err := os.ReadFile("/etc/machine-id")
	id := strings.TrimSpace(string(data))
	if err != nil || len(id) != 32 || strings.Trim(id, "0") == "" || strings.Trim(id, "0123456789abcdef") != "" {
		return ""
	}
	return id
}
