package cli

import "encoding/json"

func nativeTargetIdentity(identity string, locator Locator) string {
	// Movement is location metadata, not a new upstream occurrence.
	locator.ViewID = ""
	if locator.Backend == "herdr" {
		locator.WorkspaceID = ""
		locator.PaneID = ""
	}
	target, _ := json.Marshal(locator)
	return digest(identity + "\x00" + string(target))
}
