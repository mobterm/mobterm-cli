package cli

import (
	"context"
	"errors"
	"os"
	"slices"
)

// Only confirmed uninstall may unlink a boot unit. Bind every command to
// the verified unit named by the plan, including a parked registration.
func (u uninstallRuntime) systemRemovalCommands(ctx context.Context, run systemInstallCommand, d runtimeServiceDefinition, stamp string, check bool) error {
	if err := systemUnitCommand(ctx, run, d, "disable", check); err != nil {
		return err
	}
	args := []string{"-n"}
	if check {
		args = append(args, "-l")
	} else {
		// Recheck after systemd has stopped the process and removed the links.
		state, err := inspectRuntimeService(ctx, u.s, u.key, d.Token)
		if err != nil || !state.exists || !state.processOnly || state.pid != 0 {
			return errors.New("runtime_service_removal_unconfirmed")
		}
		if enabled, err := serviceEnabled(ctx, &d); err != nil || enabled {
			return errors.New("runtime_service_removal_unconfirmed")
		}
		if current, err := verifyRuntimeDefinition(&d); err != nil || current != stamp {
			return errors.New("runtime_service_removal_unconfirmed")
		}
	}
	for _, command := range [][]string{{"/usr/bin/unlink", d.Path}, {"/usr/bin/systemctl", "--system", "daemon-reload"}} {
		if err := run(ctx, "", "/usr/bin/sudo", append(append(args, "--"), command...)...); err != nil {
			return err
		}
	}
	return nil
}

func (u uninstallRuntime) removeSystemRegistration(ctx context.Context, versions []string, check bool) error {
	r := u.record
	d := r.Definition
	if r.DisabledSystem != nil {
		d = r.DisabledSystem
	}
	if d == nil || !d.System {
		return nil
	}
	unverified := errors.New("runtime_service_unverified")
	files, err := verifiedRuntimeServiceFiles(u.s, u.key, r, d.Token)
	if err != nil {
		return unverified
	}
	service, err := inspectRuntimeService(ctx, u.s, u.key, d.Token)
	if err != nil {
		return unverified
	}
	if files.definition == "" && !service.exists {
		return nil // An administrator already removed the registration.
	}
	if platformOS != "linux" || os.Geteuid() == 0 || !service.exists || !service.processOnly ||
		files.definition == "" || !slices.Contains(versions, files.definition+"="+files.definitionStamp) ||
		files.marker != "" && files.registration.DefinitionHash != d.Hash || !systemUnitMatchesScope(u.s, u.key, r, *d) {
		return unverified
	}
	if g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate); ok && !r.Grants[g.Pair.PairID].Confirmed {
		return errors.New("runtime_capability_not_authorized")
	}
	if service.pid != 0 {
		birth, err := processIdentity(service.pid)
		if err != nil || r.DisabledSystem != nil || files.registration.PID != service.pid || files.registration.Birth != birth ||
			!runtimeProcessImage(ctx, service.pid, r.Executable) {
			return unverified
		}
	}
	if check && checkSystemInstall(ctx, runSystemInstallCommand) != nil {
		return errUpgradeAdministrator
	}
	if err := u.systemRemovalCommands(ctx, runSystemInstallCommand, *d, files.definitionStamp, check); err != nil {
		return errUpgradeAdministrator
	}
	if !check {
		if _, err := os.Lstat(d.Path); !errors.Is(err, os.ErrNotExist) {
			return unverified
		}
		if state, err := inspectRuntimeService(ctx, u.s, u.key, d.Token); err != nil || state.exists {
			return unverified
		}
	}
	return nil
}
