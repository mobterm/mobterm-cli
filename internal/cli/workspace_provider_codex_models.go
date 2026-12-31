package cli

import (
	"context"
	"slices"
)

// A catalog request never creates or resumes a conversation. Use a neutral
// working directory so the probe cannot opt into the last project's config.
func workspaceCodexCatalog(ctx context.Context, s Store) ([]workspaceModelChoice, error) {
	if embeddedCodexHome() == "" {
		return nil, errProviderUnavailable
	}
	l, ok := conversationLauncher(ctx, "codex")
	if !ok {
		return nil, errProviderUnavailable
	}
	c, err := launchWorkspaceCodexChild(ctx, s, "/", l, workspaceBeforeCatalog)
	if err != nil {
		return nil, err
	}
	defer c.close()
	return c.modelCatalog(ctx, true)
}

// Read only the menu fields, never model instructions or provider secrets.
type workspaceCodexModel struct {
	ID, Model, DisplayName, DefaultReasoningEffort, DefaultServiceTier string
	IsDefault, Hidden                                                  bool
	SupportedReasoningEfforts                                          []struct{ ReasoningEffort string }
	ServiceTiers                                                       []struct{ ID, Name string }
	AdditionalSpeedTiers                                               []string
}

func (m workspaceCodexModel) choice() workspaceModelChoice {
	id := m.Model
	if id == "" {
		id = m.ID
	}
	choice := workspaceModelChoice{
		ID: id, Label: m.DisplayName, Default: m.IsDefault, DefaultEffort: m.DefaultReasoningEffort, DefaultSpeed: m.DefaultServiceTier,
	}
	for _, option := range m.SupportedReasoningEfforts {
		choice.Efforts = append(choice.Efforts, option.ReasoningEffort)
	}
	// Fast may have the native id "priority". Preserve the advertised tier
	// IDs and use the legacy list only on hosts without serviceTiers.
	for _, tier := range m.ServiceTiers {
		choice.Speeds = append(choice.Speeds, workspaceSpeed{ID: tier.ID, Label: tier.Name})
	}
	if len(m.ServiceTiers) == 0 {
		for _, id := range m.AdditionalSpeedTiers {
			label := id
			if id == "fast" {
				label = "Fast"
			}
			choice.Speeds = append(choice.Speeds, workspaceSpeed{ID: id, Label: label})
		}
	}
	return choice
}

func (c *workspaceCodex) modelCatalog(ctx context.Context, queryPlan bool) ([]workspaceModelChoice, error) {
	cursors := map[string]bool{}
	var choices []workspaceModelChoice
	params := map[string]any{"limit": 100}
	for {
		var page struct {
			Data       []workspaceCodexModel
			NextCursor string
		}
		if len(cursors) >= 16 || c.call(ctx, "model/list", params, &page) != nil {
			return nil, errProviderUnavailable
		}
		for _, m := range page.Data {
			if !m.Hidden {
				choices = append(choices, m.choice())
			}
		}
		if page.NextCursor == "" {
			break
		}
		if len(page.NextCursor) > 4096 || cursors[page.NextCursor] {
			return nil, errProviderTarget
		}
		cursors[page.NextCursor] = true
		params["cursor"] = page.NextCursor
	}
	choices = cleanWorkspaceCatalog(choices)
	if len(choices) == 0 {
		return nil, errProviderUnavailable
	}
	if queryPlan {
		// Collaboration modes are experimental. Older servers can still
		// offer model, reasoning and speed without this RPC.
		var modes struct{ Data []struct{ Mode string } }
		if c.call(ctx, "collaborationMode/list", map[string]any{}, &modes) == nil {
			var plan, standard bool
			for _, m := range modes.Data {
				plan = plan || m.Mode == "plan"
				standard = standard || m.Mode == "default"
			}
			for i := range choices {
				choices[i].Plan = plan && standard
			}
		}
	}
	return choices, nil
}

type workspaceCodexSelection struct {
	model   workspaceModelChoice
	options workspaceModelOptions
}

// Omitting options keeps a plain custom model usable without a catalog. A
// replacement of previously chosen options must also clear native overrides
// that would otherwise persist across turn/start on a loaded thread.
func (c *workspaceCodex) selectTurnOptions(ctx context.Context, session workspaceSession, q workspaceRequestFrame) (workspaceCodexSelection, error) {
	if q.Options == nil && (session.Options == nil || q.Model == "") {
		return workspaceCodexSelection{}, nil
	}
	if q.Model == "" {
		return workspaceCodexSelection{}, errProviderInvalid
	}
	var opts workspaceModelOptions
	if q.Options != nil {
		opts = *q.Options
	}
	// A replacement must not silently re-enable Fast. Following the session
	// already supplies its full options in doWorkspaceTurn.
	if opts.Speed == "" && session.Options != nil && session.Options.Speed != "" {
		opts.Speed = "default"
	}
	if opts.Mode == "" && session.Options != nil && session.Options.Mode == "plan" {
		opts.Mode = "default"
	}
	// If the new model has no listed default, a null effort in the native
	// default collaboration mode clears the former thread's effort.
	clearEffort := opts.Effort == "" && session.Options != nil && session.Options.Effort != ""
	choices, err := c.modelCatalog(ctx, opts.Mode != "" || clearEffort)
	if err != nil {
		return workspaceCodexSelection{}, err
	}
	index := slices.IndexFunc(choices, func(m workspaceModelChoice) bool { return m.ID == q.Model })
	var m workspaceModelChoice
	switch {
	case index >= 0:
		m = choices[index]
	case q.Options != nil:
		return workspaceCodexSelection{}, errProviderInvalid
	default:
		// Custom model IDs remain available when switching away from a
		// catalog model. Only reset the preceding thread's overrides.
		m = workspaceModelChoice{ID: q.Model, Plan: choices[0].Plan}
	}
	if clearEffort && m.DefaultEffort == "" && opts.Mode == "" && m.Plan {
		opts.Mode = "default"
	}
	if opts.Effort != "" && !slices.Contains(m.Efforts, opts.Effort) ||
		opts.Speed != "" && opts.Speed != "default" && !slices.ContainsFunc(m.Speeds, func(t workspaceSpeed) bool { return t.ID == opts.Speed }) ||
		opts.Mode != "" && (!m.Plan || opts.Mode != "plan" && opts.Mode != "default") {
		return workspaceCodexSelection{}, errProviderInvalid
	}
	if opts.Effort == "" {
		opts.Effort = m.DefaultEffort
	}
	return workspaceCodexSelection{model: m, options: opts}, nil
}

func (s workspaceCodexSelection) apply(args map[string]any, t workspaceThread) *workspaceModelOptions {
	opts, m := s.options, s.model
	if opts.Speed != "" {
		args["serviceTier"] = opts.Speed
	} else if t.Model == m.ID && (t.ServiceTier == "default" || slices.ContainsFunc(m.Speeds, func(v workspaceSpeed) bool { return v.ID == t.ServiceTier })) {
		// Never request Fast just because the catalog calls it a default.
		// The native thread may have an explicit Standard preference.
		opts.Speed = t.ServiceTier
	}
	if len(m.Speeds) == 0 {
		opts.Speed = ""
	}
	if opts.Effort != "" {
		args["effort"] = opts.Effort
	}
	if opts.Mode != "" {
		// collaborationMode overrides the top-level model/effort. Null
		// developer instructions select Codex's built-in mode instructions.
		args["collaborationMode"] = map[string]any{
			"mode":     opts.Mode,
			"settings": map[string]any{"model": m.ID, "reasoning_effort": args["effort"], "developer_instructions": nil},
		}
	}
	if opts == (workspaceModelOptions{}) {
		return nil
	}
	return &opts
}
