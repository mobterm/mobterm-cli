package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

// This is local, short-lived evidence for a manual choice. It must never
// be serialized as an Agent session or used as a delivery target.
type terminalPane struct {
	Locator                        Locator
	Agent, Directory, Title, Label string
	PID                            int
	Birth                          string
}

type terminalInventory struct {
	Panes   []terminalPane
	Partial bool
	Issues  []string
}

func (d *terminalInventory) issue(code string) {
	d.Partial = true
	if !slices.Contains(d.Issues, code) {
		d.Issues = append(d.Issues, code)
	}
}

func inventoryOwned(i os.FileInfo) bool {
	st, ok := i.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid())
}

func inventorySocket(path string) bool {
	if !filepath.IsAbs(path) || len(path) > 512 || strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return false
	}
	i, err := targetSocketInfo(path)
	return err == nil && inventoryOwned(i)
}

// tmux can canonicalize a /tmp path on macOS. Never follow an unrelated
// socket path advertised by the server we are checking.
func inventorySameSocket(requested, reported string) bool {
	if !inventorySocket(reported) {
		return false
	}
	if requested == "" || requested == reported {
		return true
	}
	a, e1 := os.Lstat(requested)
	b, e2 := os.Lstat(reported)
	return e1 == nil && e2 == nil && os.SameFile(a, b)
}

// Enumerate only the account's protected tmux directory. A custom -S
// socket is considered solely when configured or previously observed.
func inventoryTmuxSockets(hints []string) ([]string, bool) {
	base := os.Getenv("TMUX_TMPDIR")
	if base == "" {
		base = "/tmp"
	}
	dir := filepath.Join(base, "tmux-"+strconv.Itoa(os.Geteuid()))
	var paths []string
	limited := false
	add := func(path string) {
		if slices.Contains(paths, path) {
			return
		}
		if len(paths) >= maxDiscoverySessions {
			limited = true
			return
		}
		if inventorySocket(path) {
			paths = append(paths, path)
		}
	}
	for _, path := range hints {
		add(path)
	}
	i, err := os.Lstat(dir)
	if err != nil {
		return paths, limited || !os.IsNotExist(err)
	}
	if !i.IsDir() || !inventoryOwned(i) || i.Mode().Perm()&0022 != 0 {
		return paths, true
	}
	d, err := os.Open(dir)
	if err != nil {
		return paths, true
	}
	defer d.Close()
	actual, err := d.Stat()
	if err != nil || !os.SameFile(i, actual) {
		return paths, true
	}
	add(filepath.Join(dir, "default"))
	entries, _ := d.ReadDir(maxDiscoverySessions + 1)
	for _, entry := range entries {
		if entry.Type()&os.ModeSocket != 0 {
			add(filepath.Join(dir, entry.Name()))
		}
	}
	return paths, limited || len(entries) > maxDiscoverySessions
}

func discoverTerminalInventory(ctx context.Context, s Store, installation string) terminalInventory {
	var out terminalInventory
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	jobs, err := foregroundTerminalJobs(ctx, s)
	if err != nil {
		out.issue("limited")
		return out
	}
	var namespaces, observed []string
	if runs, err := loadRuns(s); err == nil {
		for _, r := range runs.Runs {
			l := r.Locator
			if l.InstallationID != installation || l.validate() != nil {
				continue
			}
			switch l.Backend {
			case "tmux":
				if len(observed) < maxDiscoverySessions && !slices.Contains(observed, l.Namespace) {
					observed = append(observed, l.Namespace)
				}
			case "herdr":
				if len(namespaces) < maxDiscoverySessions && !slices.Contains(namespaces, l.Namespace) {
					namespaces = append(namespaces, l.Namespace)
				}
			}
		}
	}
	type target struct{ socket, namespace string }
	var targets []target
	tmux, configured, tmuxErr := workspaceTmux(s)
	paths, limited := inventoryTmuxSockets(append(configured, observed...))
	if limited {
		out.issue("limited")
	}
	if tmuxErr != nil {
		if len(paths) > 0 || tmuxErr.Error() != "not_installed" {
			out.issue("tmux_unavailable")
		}
		paths = nil
	}
	var active []string
	names, issue := workspaceHerdrNamespaces(namespaces)
	if issue != "" {
		out.issue(issue)
	}
	for _, ns := range names {
		path, e := herdrSocket(ns)
		if e != nil {
			out.issue("herdr_unavailable")
		} else if inventorySocket(path) {
			active = append(active, ns)
		} else if _, e := os.Lstat(path); !os.IsNotExist(e) {
			out.issue("herdr_unavailable")
		}
	}
	// Interleave backends so a group of unresponsive named servers cannot
	// consume the whole budget before the other multiplexer gets a turn.
	for i := range max(len(paths), len(active)) {
		if i < len(paths) {
			targets = append(targets, target{socket: paths[i]})
		}
		if i < len(active) {
			targets = append(targets, target{namespace: active[i]})
		}
	}
	// One bad socket must not block discovery of the other servers.
	results := make([]terminalInventory, len(targets))
	var workers sync.WaitGroup
	work := make(chan int, len(targets))
	for i := range targets {
		work <- i
	}
	close(work)
	for range min(4, len(targets)) {
		workers.Go(func() {
			for i := range work {
				if ctx.Err() != nil {
					return
				}
				t := targets[i]
				scan, stop := context.WithTimeout(ctx, 1500*time.Millisecond)
				if t.namespace != "" {
					results[i] = inventoryHerdr(scan, installation, t.namespace, jobs)
				} else {
					results[i] = inventoryTmux(scan, installation, tmux, t.socket, jobs)
				}
				if scan.Err() != nil {
					results[i].issue("timeout")
				}
				stop()
			}
		})
	}
	workers.Wait()
	if ctx.Err() != nil {
		out.issue("timeout")
	}
	seen := map[Locator]bool{}
	for _, result := range results {
		for _, issue := range result.Issues {
			out.issue(issue)
		}
		for _, p := range result.Panes {
			if !seen[p.Locator] {
				out.Panes = append(out.Panes, p)
				seen[p.Locator] = true
			}
		}
	}
	return out
}

func inventoryTmux(ctx context.Context, installation, executable, socket string, jobs terminalJobs) terminalInventory {
	var out terminalInventory
	q := workspaceQuery{V: 1, Executable: executable, Socket: socket}
	// Keep titles and labels out of the machine-readable identity query.
	raw, err := q.run(ctx, "-N", "-u", "list-panes", "-a", "-F", "#{socket_path}\t#{pane_id}\t#{pane_pid}")
	if errors.Is(err, noTmuxServer) {
		return out
	}
	if err != nil {
		out.issue("tmux_unavailable")
		return out
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(raw), "\n"), "\n") {
		if ctx.Err() != nil {
			break
		}
		f := strings.Split(line, "\t")
		if len(f) != 3 || !tmuxPane.MatchString(f[1]) {
			out.issue("tmux_unavailable")
			continue
		}
		sid, _ := strconv.Atoi(f[2])
		if sid <= 1 || len(jobs[sid]) == 0 {
			continue
		}
		if len(out.Panes) >= maxDiscoverySessions {
			out.issue("limited")
			break
		}
		if !inventorySameSocket(socket, f[0]) {
			out.issue("tmux_unavailable")
			continue
		}
		p, ok := jobs.pane(ctx, sid)
		if !ok {
			continue
		}
		info, e := q.run(ctx, "-N", "-u", "display-message", "-p", "-t", f[1], "#{session_name}\t#{window_index}\t#{pane_index}\t#{pane_current_path}\t#{pane_title}")
		if e == nil {
			v := strings.Split(strings.TrimSuffix(string(info), "\n"), "\t")
			if len(v) == 5 && intText(v[1]) && intText(v[2]) {
				if len(v[0]) <= 96 && cleanTerminalText(v[0]) == v[0] && strings.IndexFunc(v[0], unicode.IsControl) < 0 {
					p.Label = v[0] + " · " + v[1] + "." + v[2]
				}
				p.Directory = v[3]
				if len(v[4]) <= 512 {
					p.Title = v[4]
				}
			}
		}
		p.project(ctx, p.Directory)
		loc, pid, err := captureTmuxProcess(ctx, executable, installation, f[0], f[1], processIdentity)
		if err != nil || pid != sid || loc.validate() != nil || !p.alive(ctx, sid) {
			out.issue("limited")
			continue
		}
		p.Locator = loc
		out.Panes = append(out.Panes, p)
	}
	return out
}

func inventoryHerdr(ctx context.Context, installation, ns string, jobs terminalJobs) terminalInventory {
	var out terminalInventory
	path, err := herdrSocket(ns)
	before, instance, e := readHerdrSnapshot(ctx, ns, "")
	if err != nil || e != nil || len(before.Panes) > maxPanesPerSession {
		out.issue("herdr_unavailable")
		return out
	}
	for _, pane := range before.Panes {
		if ctx.Err() != nil {
			break
		}
		if len(out.Panes) >= maxDiscoverySessions {
			out.issue("limited")
			break
		}
		if !simpleID.MatchString(pane.PaneID) {
			out.issue("herdr_unavailable")
			break
		}
		sid, e := herdrShellPID(ctx, path, pane.PaneID)
		if e != nil {
			out.issue("herdr_unavailable")
			continue
		}
		p, ok := jobs.pane(ctx, sid)
		if !ok {
			continue
		}
		p.project(ctx, "")
		l, e := locatorFromHerdr(installation, ns, pane.PaneID, instance, before)
		if e != nil {
			out.issue("herdr_unavailable")
			continue
		}
		now, e := queryHerdrTarget(ctx, installation, ns, pane.PaneID, pane.TerminalID, instance)
		if e != nil || now != l || !p.alive(ctx, sid) {
			out.issue("limited")
			continue
		}
		p.Locator = l
		p.Label = ns + " · " + l.ViewID + " · " + l.PaneID
		if len(pane.Title) <= 512 {
			p.Title = pane.Title
		}
		out.Panes = append(out.Panes, p)
	}
	return out
}
