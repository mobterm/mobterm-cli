package cli

import (
	_ "embed"
	"encoding/json"
	"runtime"
	"runtime/debug"
	"sync"
)

const platformOS = runtime.GOOS

// The release name includes the instruction-set variant. A local ARMv6
// build must never select an ARMv7 update just because GOARCH is "arm".
var platformArch = func() string {
	if runtime.GOARCH == "arm" {
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, setting := range info.Settings {
				if setting.Key == "GOARM" && setting.Value == "7" {
					return "armv7"
				}
			}
		}
	}
	return runtime.GOARCH
}()

//go:embed targets.json
var targetData []byte

type distributionTarget struct {
	OS, Arch string
	Legacy   bool
}

func (t distributionTarget) archive(version string) string {
	return "mobterm-cli_" + version + "_" + t.OS + "_" + t.Arch + ".tar.gz"
}

// Only release operations need the complete list.
var distributionTargets = sync.OnceValue(func() []distributionTarget {
	var targets []distributionTarget
	if json.Unmarshal(targetData, &targets) != nil {
		return nil
	}
	return targets
})

func releaseTarget(system, arch string) (distributionTarget, bool) {
	for _, target := range distributionTargets() {
		if target.OS == system && target.Arch == arch {
			return target, true
		}
	}
	return distributionTarget{}, false
}
