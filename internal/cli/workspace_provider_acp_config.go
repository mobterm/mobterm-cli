package cli

import (
	"context"
	"encoding/json"
	"slices"
)

// IDs are fixed by the adapters. Never forward a phone-supplied configId, an
// arbitrary mode (some grant permissions), or unrelated session settings.
type workspaceACPConfig struct {
	model, effortID, effort, normal, mode string
	efforts                               []string
}

type workspaceACPConfigOption struct {
	ID, Type     string
	CurrentValue json.RawMessage
	Options      []struct {
		Value   string
		Options []struct{ Value string }
	}
}

func (o workspaceACPConfigOption) values() []string {
	var values []string
	add := func(value string) {
		if len(values) < 24 && workspaceOptionID.MatchString(value) && !slices.Contains(values, value) {
			values = append(values, value)
		}
	}
	for _, item := range o.Options {
		add(item.Value)
		for _, nested := range item.Options {
			add(nested.Value)
		}
	}
	return values
}

func readWorkspaceACPConfig(agent string, options []workspaceACPConfigOption) workspaceACPConfig {
	var config workspaceACPConfig
	effortID, normal := "thought_level", "default"
	switch agent {
	case "omp":
		effortID = "thinking"
	case "opencode":
		effortID, normal = "effort", "build"
	}
	for _, o := range options {
		var current string
		if o.Type != "" && o.Type != "select" || json.Unmarshal(o.CurrentValue, &current) != nil {
			continue
		}
		switch o.ID {
		case "model":
			if workspaceModelName.MatchString(current) {
				config.model = current
			}
		case effortID:
			config.effortID, config.efforts = o.ID, o.values()
			if slices.Contains(config.efforts, current) {
				config.effort = current
			}
		case "mode":
			modes := o.values()
			if (current == normal || current == "plan") && slices.Contains(modes, normal) && slices.Contains(modes, "plan") {
				config.normal, config.mode = normal, current
			}
		}
	}
	return config
}

func (cfg workspaceACPConfig) publish(w *workspaceSession) {
	w.Model, w.Options, w.Catalog = cfg.model, nil, nil
	if cfg.model == "" {
		return
	}
	if len(cfg.efforts) > 0 || cfg.normal != "" {
		w.Catalog = []workspaceModelChoice{{ID: cfg.model, Efforts: cfg.efforts, Plan: cfg.normal != ""}}
	}
	if cfg.effort != "" || cfg.mode != "" {
		w.Options = &workspaceModelOptions{Effort: cfg.effort, Mode: cfg.mode}
		if cfg.mode != "" && cfg.mode == cfg.normal {
			w.Options.Mode = "default"
		}
	}
}

func (c *workspaceACP) setChoice(ctx context.Context, id, value string) error {
	raw, err := c.call(ctx, "session/set_config_option", map[string]string{
		"sessionId": c.native, "configId": id, "value": value,
	}, nil)
	if err != nil {
		return err
	}
	var result struct{ ConfigOptions []workspaceACPConfigOption }
	if json.Unmarshal(raw, &result) != nil {
		return errProviderUnknown
	}
	if len(result.ConfigOptions) == 0 && id == "model" {
		// Original model-only adapters acknowledged the selection with {}.
		// No effort or mode from the old model can be carried forward.
		c.config = workspaceACPConfig{model: value}
		return nil
	}
	c.config = readWorkspaceACPConfig(c.agent, result.ConfigOptions)
	return nil
}

// Apply mode first because a transition can also change the active model.
// Each response replaces the full config. Recheck the final combination before
// allowing session/prompt, including on a reused process and on cold resume.
func (c *workspaceACP) configure(ctx context.Context, model string, options workspaceModelOptions) error {
	mode := options.Mode
	if mode != "" {
		if c.config.normal == "" || mode != "plan" && mode != "default" {
			return errProviderAction
		}
		if mode == "default" {
			mode = c.config.normal
		}
		if c.config.mode != mode {
			if err := c.setChoice(ctx, "mode", mode); err != nil {
				return err
			}
		}
	}
	if model != "" && model != c.config.model {
		if err := c.setChoice(ctx, "model", model); err != nil {
			return err
		}
	}
	if options.Effort != "" && options.Effort != c.config.effort {
		if !slices.Contains(c.config.efforts, options.Effort) {
			return errProviderAction
		}
		if err := c.setChoice(ctx, c.config.effortID, options.Effort); err != nil {
			return err
		}
	}
	// OpenCode and older Antigravity clients can request a variant as
	// part of the model ID. ACP returns the family and effort separately.
	if model != "" && c.config.model != model {
		sep := map[string]string{"opencode": "/", "antigravity": "-"}[c.agent]
		if sep == "" || c.config.effort == "" || model != c.config.model+sep+c.config.effort {
			return errProviderAction
		}
	}
	if mode != "" && c.config.mode != mode ||
		options.Effort != "" && c.config.effort != options.Effort {
		return errProviderAction
	}
	return nil
}
