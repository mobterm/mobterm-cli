package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"time"
)

type endpointRow struct {
	Host    string `json:"host"`
	Primary bool   `json:"primary"`
	Active  bool   `json:"active"`
	Status  string `json:"status"`
	endpointHealth
}

type endpointReport struct {
	Version     int           `json:"v"`
	Environment string        `json:"environment"`
	Mode        string        `json:"mode"`
	Current     string        `json:"current"`
	Revision    int64         `json:"revision"`
	Fresh       bool          `json:"manifest_valid"`
	Fetched     int64         `json:"fetched_at,omitempty"`
	Expires     int64         `json:"expires_at,omitempty"`
	Probed      int64         `json:"probed_at,omitempty"`
	Offline     bool          `json:"offline"`
	Endpoints   []endpointRow `json:"endpoints"`
}

func (c endpointCache) report(e endpointOrigin, now int64) endpointReport {
	r := endpointReport{
		Version: 1, Environment: e.name, Mode: "auto", Current: c.Active, Revision: c.Manifest.Revision,
		Fresh: c.Manifest.fresh(now), Fetched: c.Fetched, Expires: c.Manifest.Expires, Probed: c.Probed, Offline: c.Offline,
	}
	if c.Manual {
		r.Mode = "manual"
	}
	for _, host := range c.hosts(e, now) {
		h := c.Health[host]
		status := "good"
		switch {
		case c.Offline || h.Observed == 0 || now-h.Observed > 3600:
			status = "unknown"
		case h.Failures >= 2:
			status = "unreachable"
		case h.score() >= 900:
			status = "poor"
		case h.Failures > 0 || h.Pending > 0 || h.score() >= 350:
			status = "degraded"
		}
		r.Endpoints = append(r.Endpoints, endpointRow{host, host == e.primary, host == c.Active, status, h})
	}
	return r
}

func (r endpointReport) display(out humanResult) {
	out.line("title", "API endpoints ("+r.Environment+")")
	out.line("", fmt.Sprintf("Current  %s  (%s)", r.Current, r.Mode))
	if !r.Fresh {
		out.line("warning", "No current signed list. Using the primary endpoint only.")
	} else if time.Now().Unix()-r.Fetched > 120 {
		out.line("warning", "Refresh unavailable. Showing the last verified list.")
	}
	if r.Offline {
		out.line("warning", "No route responded. Keeping the current selection.")
	}
	fmt.Fprintln(out.out)
	width := 0
	for _, row := range r.Endpoints {
		width = max(width, len(row.Host))
	}
	for _, row := range r.Endpoints {
		role := map[string]string{"good": "success", "degraded": "warning", "poor": "error", "unreachable": "error"}[row.Status]
		status := row.Status
		if row.Latency > 0 && row.Status != "unknown" && row.Failures == 0 {
			status += fmt.Sprintf("  %d ms", row.Latency)
		}
		if row.Primary {
			status += "  primary"
		}
		mark := "  "
		if row.Active {
			mark = "* "
		}
		if width+len(status)+4 > out.caps.Width {
			out.line("", mark+row.Host)
			out.line(role, "    "+status)
		} else {
			out.line(role, fmt.Sprintf("%s%-*s  %s", mark, width, row.Host, status))
		}
	}
}

func endpointsCommand(ctx context.Context, s Store, args []string) (any, error) {
	invalid := errors.New("expected endpoints list, probe, use HOST or auto")
	if len(args) == 0 {
		return nil, invalid
	}
	action, options := args[0], args[1:]
	host := ""
	switch action {
	case "use":
		if len(options) == 0 || options[0] == "" {
			return nil, invalid
		}
		host, options = options[0], options[1:]
	case "auto", "list", "probe":
	default:
		return nil, invalid
	}
	var env string
	f, err := flags("endpoints", options, func(f *flag.FlagSet) {
		f.Bool("json", false, "")
		f.StringVar(&env, "environment", "production", "")
	})
	if err != nil || f.NArg() > 0 {
		return nil, invalid
	}
	for _, e := range endpointOrigins {
		if e.name != env {
			continue
		}
		if host != "" && host != e.primary && !e.proxy(host) {
			return nil, errors.New("invalid endpoint for this environment")
		}
		store := endpointStore{s, e}
		c := store.read()
		if action == "auto" {
			if _, err = store.selectMode(ctx, ""); err != nil {
				return nil, errors.New("could not save endpoint preference")
			}
		}
		now := time.Now().Unix()
		force := action == "probe" || action == "auto" || action == "use" && !slices.Contains(c.hosts(e, now), host)
		if force || c.needsRefresh(now) {
			c, err = store.client().refresh(ctx, force, false)
			if err != nil {
				return nil, errors.New("could not refresh endpoint state")
			}
		}
		if action == "use" {
			c, err = store.selectMode(ctx, host)
			if err != nil {
				return nil, err
			}
		}
		return c.report(e, time.Now().Unix()), nil
	}
	return nil, errors.New("use --environment production or sandbox")
}
