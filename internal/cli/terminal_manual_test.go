package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Invoked by scripts/test-terminal-manual.py only. The server already has
// Codex running, but no Mobterm integration, reminder or terminal binding.
func TestWorkspaceTerminalManualCodex(t *testing.T) {
	mux := os.Getenv("MOBTERM_MANUAL_TERMINAL")
	if mux == "" {
		t.Skip("requires the isolated manual terminal fixture")
	}
	root := os.Getenv("HOME")
	panes := strings.Split(os.Getenv("MOBTERM_MANUAL_PANES"), ",")
	work, err := os.Getwd()
	if err != nil || mux != "tmux" && mux != "herdr" || filepath.Base(root) != mux ||
		!strings.HasPrefix(filepath.Base(filepath.Dir(root)), "mt-codex-") ||
		work != filepath.Join(root, "work") || os.Getenv("CODEX_HOME") != filepath.Join(root, "profile") ||
		os.Getenv("TMUX_TMPDIR") != root || os.Getenv("XDG_CONFIG_HOME") != filepath.Join(root, "config") ||
		os.Getenv("TMPDIR") != filepath.Join(root, "tmp") || len(panes) > 2 || panes[0] == "" || os.Geteuid() == 0 {
		t.Fatal("invalid manual terminal fixture")
	}
	path := os.Getenv("PATH")
	f := newWorkspaceFixtureWithDirectory(t)
	t.Setenv("HOME", root)
	t.Setenv("PATH", path)
	t.Setenv("CODEX_HOME", filepath.Join(root, "profile"))

	list := f.call(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != len(panes) {
		t.Fatalf("wanted %d isolated threads, got %d (%s)", len(panes), len(list.Sessions), list.Error)
	}
	for _, row := range list.Sessions {
		if row.Agent != "codex" || row.Source != "external" || row.Directory != work {
			t.Fatal("unexpected thread origin")
		}
		choices := map[string]string{}
		offline := func(t *testing.T, _ string, q workspaceRequestFrame) workspaceReceipt {
			return inspectOfflineTerminal(t.Context(), f.srv.store, f.api, q)
		}
		for route, inspect := range []func(*testing.T, string, workspaceRequestFrame) workspaceReceipt{f.call, f.relay, offline} {
			q := f.frame("terminal_resolve", &row)
			q.Revision = ""
			r := inspect(t, "inspect", q)
			res := r.TerminalResolution
			if r.State != "completed" || res == nil || r.Session == nil || r.Session.ID != row.ID {
				t.Fatal("missing terminal receipt", r.State, r.Error)
			}
			if len(panes) == 1 {
				if res.Kind != "exact" || r.Locator == nil || r.Locator.Backend != mux ||
					r.Locator.PaneID != panes[0] || r.Locator.validate() != nil || len(res.Candidates) != 0 {
					t.Fatalf("route %d, embedded TUI must resolve exactly: %s, %s, %v, pane=%t, shell=%t",
						route, res.Kind, res.Reason, res.Issues, r.Locator != nil, r.Shell != "")
				}
				continue
			}
			if (res.Kind != "candidates" && res.Kind != "partial") || r.Locator != nil || r.Shell != "" ||
				len(res.Candidates) != len(panes) || res.Reason != "shared_daemon" {
				t.Fatal("expected both shared-daemon candidates", res.Kind, res.Reason, res.Issues, len(res.Candidates))
			}
			seen := map[string]bool{}
			for _, c := range res.Candidates {
				l := c.Locator
				if c.ID == "" || l.validate() != nil || l.Backend != mux || !slices.Contains(panes, l.PaneID) ||
					seen[l.PaneID] || !slices.Contains(c.Match, "project") {
					t.Fatal("incorrect manual terminal candidate", c.Match)
				}
				if old, ok := choices[l.PaneID]; ok && c.ID != old {
					t.Fatal("live candidate identity changed across transports")
				}
				choices[l.PaneID] = c.ID
				seen[l.PaneID] = true
			}
		}
	}
}
