package cli

import (
	"context"
	"errors"
)

// Only internal installation code can select these actions. They reuse the
// native installers' validation, edits and journals without authorizing the
// broader repairs that a user can request with hooks install.
const (
	firstInstall        = "first_install"
	previewFirstInstall = "preview_first_install"
)

func initialHookAction(action string) bool {
	return action == firstInstall || action == previewFirstInstall
}

// Check again under the same lock used to publish the ownership journal. An
// explicit uninstall racing a probe must win even after its files are gone.
func checkFirstInstall(s Store, agent, component string) error {
	disabled, err := integrationOptedOut(s, agent)
	if err != nil {
		return err
	}
	if disabled {
		return errAdapterDisabled
	}
	exists, err := reconcileCandidate(s, agent, component)
	if err != nil {
		return err
	}
	if exists {
		return diagnosticError("ownership_ambiguous", errors.New("integration ownership changed"))
	}
	return nil
}

func installNewComponent(ctx context.Context, s Store, agent, component, executable string, check bool) reconcileComponent {
	action := firstInstall
	if check {
		action = previewFirstInstall
	}
	var err error
	if component == "hooks" {
		err = changeClassicHooks(ctx, s, agent, action, "", executable, false)
	} else {
		err = changeNativeHooks(ctx, s, agent, action, "", executable, false)
	}
	if err != nil {
		row := reconcileComponent{Component: component, Status: "attention", Reason: "ownership_conflict", Activation: "unknown"}
		switch {
		case errors.Is(err, errAdapterDisabled):
			row.Reason = "disabled"
			return row.withDiagnostic("user_disabled", "agent_settings")
		case errors.Is(err, errAdapterSettings):
			return row.withError(err, "agent_settings", "enablement_unconfirmed")
		case ctx.Err() != nil:
			row.Reason = "write_failed"
		default:
			if e, ok := errors.AsType[*integrationError](err); ok {
				if spec, found := integrationDiagnostics[e.code]; found {
					row.Reason = spec.reason
				}
			}
		}
		return row.withError(err, "agent_config", "")
	}
	row := reconcileComponent{Component: component, Status: "updated", Reason: "updated", Activation: "restart_required"}
	if check {
		row.Status, row.Reason = "available", "template_changed"
	}
	if agent == "codex" {
		row.Activation = "native_review_required"
	} else if check && component == "adapter" {
		row.Activation = "unknown"
	}
	return row
}
