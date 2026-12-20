package cli

import "context"

// The running process describes its own capabilities. The installation hint is
// independently matched against the current on-disk slot and is display only.
type runtimeInventory struct {
	HostOS            string   `json:"host_os,omitempty"`
	V                 int      `json:"v"`
	Version           string   `json:"running_version"`
	Capabilities      []string `json:"runtime_capabilities"`
	ServiceLevel      string   `json:"service_level"`
	PolicySource      string   `json:"policy_source,omitempty"`
	InstallGeneration string   `json:"install_generation,omitempty"`
}

func inspectRuntimeInventory(ctx context.Context, s Store, api API, key string) (runtimeInventory, error) {
	var inventory runtimeInventory
	if err := refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
		return inventory, err
	}
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		return inventory, err
	}
	seedRuntimeHostWatch(ctx, r)
	var service runtimeStatus
	setRuntimeServiceLevel(ctx, s, key, r, &service)
	if err = runtimeBusinessLocalCheck(ctx, s); err != nil {
		return inventory, err
	}
	inventory = runtimeInventory{V: 1, HostOS: hostOS(), Version: version, Capabilities: runtimeBusinessCapabilities, ServiceLevel: service.ServiceLevel, PolicySource: r.PolicySource}
	if officialInstallPath(r.Executable) {
		p, err := readInstallProvenance(r.Executable)
		if err == nil && p.Generation != "untracked" && p.matchesImageHint(r.Executable) {
			inventory.InstallGeneration = p.Generation
		}
	}
	return inventory, nil
}
