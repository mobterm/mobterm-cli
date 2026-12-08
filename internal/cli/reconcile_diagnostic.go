package cli

import (
	"encoding/json"
	"errors"
	"slices"
)

// These fields cross the CLI protocol boundary. They only carry local vocabulary.
type integrationDiagnostic struct {
	V       int    `json:"v"`
	Code    string `json:"code"`
	Subject string `json:"subject"`
	Action  string `json:"action"`
}

type diagnosticDefinition struct{ reason, action, description string }

var integrationDiagnostics = map[string]diagnosticDefinition{
	"managed_semantics_changed":  {"ownership_conflict", "run_doctor", "Managed configuration differs from its ownership record. Compare them with Doctor."},
	"ownership_ambiguous":        {"ownership_conflict", "review_ownership", "Integration ownership is unclear. Review the candidates against the ownership record."},
	"hook_sources_mixed":         {"ownership_conflict", "inspect_config", "Hooks exist in both configuration sources. Review both sources and their handlers."},
	"config_source_changed":      {"ownership_conflict", "inspect_config", "The active hook source differs from the recorded source. Review the hook definitions in both sources."},
	"config_root_changed":        {"ownership_conflict", "verify_paths", "The effective Agent configuration location has changed. Compare it with the recorded location."},
	"cli_path_changed":           {"ownership_conflict", "verify_paths", "The CLI installation path differs from the recorded path. Verify which installation owns the integration."},
	"record_read_failed":         {"ownership_conflict", "run_doctor", "The integration ownership record could not be read. Run Doctor and check access to the record."},
	"record_invalid":             {"ownership_conflict", "run_doctor", "The integration ownership record is invalid. Use Doctor to inspect the affected installation."},
	"config_read_failed":         {"ownership_conflict", "inspect_config", "Configuration data could not be read. Check access to the effective file and its parent directory."},
	"config_parse_failed":        {"ownership_conflict", "inspect_config", "The configuration format is invalid. Inspect the effective Agent configuration."},
	"config_too_large":           {"ownership_conflict", "inspect_config", "Configuration data exceeds the supported size. Check the size of the effective file."},
	"unsafe_owner":               {"ownership_conflict", "inspect_file_safety", "File ownership could not be verified as safe. Inspect the owner of the file and its parent directories."},
	"unsafe_permissions":         {"ownership_conflict", "inspect_file_safety", "File permissions do not permit safe management. Inspect the permissions of the file and its parent directories."},
	"unsafe_file_type":           {"ownership_conflict", "inspect_file_safety", "The path contains a link or an unexpected file type. Inspect the effective path and its parent directories."},
	"user_disabled":              {"disabled", "review_agent_settings", "Agent settings disable this integration. Review the settings if you want it enabled."},
	"managed_component_removed":  {"disabled", "review_agent_settings", "A recorded integration component is missing. Review the Agent settings and your removal choice."},
	"enablement_unconfirmed":     {"ownership_conflict", "review_agent_settings", "The Agent enablement setting could not be verified. Inspect its value in the Agent settings."},
	"pending_operation_conflict": {"pending_conflict", "inspect_pending_operation", "A previous integration operation needs review. Inspect its outcome using the original CLI."},
	"edit_span_unavailable":      {"ownership_conflict", "inspect_config", "The managed configuration cannot be edited safely in its current layout. Inspect its scope and surrounding definitions."},
	"config_write_limited":       {"write_failed", "inspect_config", "The configuration could not be changed while preserving its access, attributes or link target. Inspect the affected file."},
	"maintenance_in_progress":    {"write_failed", "retry_after_maintenance", "Installation maintenance prevented the update. Check the maintenance status before retrying."},
}

var diagnosticSubjects = []string{"agent_config", "hooks_file", "ownership_record", "owned_asset", "installation", "transaction", "agent_settings"}

func (d integrationDiagnostic) valid(status, reason string) bool {
	spec, known := integrationDiagnostics[d.Code]
	return known && d.V == 1 && status == "attention" && (spec.reason == reason || d.Code == "maintenance_in_progress" && reason == d.Code) &&
		d.Action == spec.action && slices.Contains(diagnosticSubjects, d.Subject)
}

func (c reconcileComponent) withDiagnostic(code, subject string) reconcileComponent {
	d := integrationDiagnostic{V: 1, Code: code, Subject: subject, Action: integrationDiagnostics[code].action}
	if d.valid(c.Status, c.Reason) {
		c.Diagnostic = &d
	}
	return c
}

type integrationError struct {
	code string
	err  error
}

func (e *integrationError) Error() string { return e.err.Error() }
func (e *integrationError) Unwrap() error { return e.err }

func diagnosticError(code string, err error) error { return &integrationError{code, err} }

func (c reconcileComponent) withError(err error, subject, fallback string) reconcileComponent {
	if c.Reason == "pending_conflict" {
		return c
	}
	var evidence *integrationError
	if errors.As(err, &evidence) {
		code := evidence.code
		if subject == "ownership_record" && code == "config_too_large" {
			code = "record_invalid"
		}
		if code == "record_invalid" {
			subject = "ownership_record"
		}
		return c.withDiagnostic(code, subject)
	}
	return c.withDiagnostic(fallback, subject)
}

// Decode optional detail independently so another CLI version can extend or
// change it without discarding a valid v1 component or relaying arbitrary data.
func (c *reconcileComponent) UnmarshalJSON(data []byte) error {
	type core reconcileComponent
	var wire struct {
		core
		Diagnostic json.RawMessage `json:"diagnostic"`
		Enablement json.RawMessage `json:"enablement"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*c = reconcileComponent(wire.core)
	var enabled string
	if c.Component == "adapter" && (c.Status == "current" || c.Status == "available" || c.Status == "updated") &&
		json.Unmarshal(wire.Enablement, &enabled) == nil && enabled == "unknown" {
		c.Enablement = enabled
	}
	var detail integrationDiagnostic
	if json.Unmarshal(wire.Diagnostic, &detail) == nil && detail.valid(c.Status, c.Reason) {
		c.Diagnostic = &detail
	}
	return nil
}

func settingsReadError(err error) error {
	if evidence, ok := errors.AsType[*integrationError](err); ok {
		return diagnosticError(evidence.code, errAdapterSettings)
	}
	return diagnosticError("config_read_failed", errAdapterSettings)
}
