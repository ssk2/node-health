package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/store"
)

func cmdMachines(ctx context.Context, args []string, d deps) error {
	fs := flag.NewFlagSet("machines", flag.ContinueOnError)
	state := fs.String("state", "", "only machines in this state, e.g. QUARANTINED (comma-separated for several)")
	profileName := fs.String("profile", "", "only machines of this accelerator profile")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usagef("machines takes no arguments, got %q", pos[0])
	}
	f := store.MachineFilter{Profile: *profileName}
	for _, s := range strings.Split(*state, ",") {
		if s = strings.ToUpper(strings.TrimSpace(s)); s != "" {
			f.States = append(f.States, fsm.State(s))
		}
	}
	st, err := d.openStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	return renderMachines(ctx, d.stdout, st, f, d.now())
}

func cmdMachine(ctx context.Context, args []string, d deps) error {
	fs := flag.NewFlagSet("machine", flag.ContinueOnError)
	limit := fs.Int("events", 20, "how many recent events, transitions and preflight runs to show")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("machine needs one machine ID or node name")
	}
	if *limit < 1 {
		return usagef("--events must be at least 1")
	}
	st, err := d.openStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	return renderMachine(ctx, d.stdout, st, pos[0], *limit, d.now())
}

// renderMachines writes the table of machines: one row per piece of
// hardware, ordered by node name.
func renderMachines(ctx context.Context, w io.Writer, r store.Reader, f store.MachineFilter, now time.Time) error {
	ms, err := r.ListMachines(ctx, f)
	if err != nil {
		return err
	}
	sort.Slice(ms, func(i, j int) bool {
		a, b := ms[i], ms[j]
		// Machines with no node (detached, or retired hardware) go last.
		if (a.NodeName == "") != (b.NodeName == "") {
			return b.NodeName == ""
		}
		if a.NodeName != b.NodeName {
			return a.NodeName < b.NodeName
		}
		if !a.StateSince.Equal(b.StateSince) {
			return a.StateSince.After(b.StateSince)
		}
		return a.ID < b.ID
	})
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNODE\tPROFILE\tSTATE\tSINCE")
	for _, m := range ms {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", m.ID, dash(m.NodeName), m.AcceleratorProfile, m.State, since(m.StateSince, now))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(ms) == 0 {
		fmt.Fprintln(w, "no machines")
	}
	return nil
}

// findMachine resolves what the user typed: a machine ID, the name of a
// node (the machine attached to it now, else the latest hardware that ran
// under that name), or a unique prefix of a machine ID.
func findMachine(ctx context.Context, r store.Reader, ref string) (store.Machine, error) {
	m, err := r.GetMachine(ctx, ref)
	if err == nil || !errors.Is(err, store.ErrNotFound) {
		return m, err
	}
	m, err = r.GetMachineByNode(ctx, ref)
	if err == nil || !errors.Is(err, store.ErrNotFound) {
		return m, err
	}
	all, err := r.ListMachines(ctx, store.MachineFilter{})
	if err != nil {
		return store.Machine{}, err
	}
	var byNode, byPrefix []store.Machine
	for _, m := range all {
		if m.NodeName == ref {
			byNode = append(byNode, m)
		}
		if len(ref) >= 4 && strings.HasPrefix(m.ID, ref) {
			byPrefix = append(byPrefix, m)
		}
	}
	switch {
	case len(byNode) > 0:
		sort.Slice(byNode, func(i, j int) bool { return byNode[i].FirstSeen.After(byNode[j].FirstSeen) })
		return byNode[0], nil
	case len(byPrefix) == 1:
		return byPrefix[0], nil
	case len(byPrefix) > 1:
		return store.Machine{}, fmt.Errorf("%q matches %d machines; give more of the ID", ref, len(byPrefix))
	}
	return store.Machine{}, fmt.Errorf("no machine with ID or node name %q", ref)
}

// renderMachine writes one machine's detail: identity, devices, and its
// recent events, transitions, repair actions and preflight runs.
func renderMachine(ctx context.Context, w io.Writer, r store.Reader, ref string, limit int, now time.Time) error {
	m, err := findMachine(ctx, r, ref)
	if err != nil {
		return err
	}

	node := "none"
	if m.NodeName != "" {
		node = m.NodeName + " (not attached now; last node this hardware ran as)"
		if att, err := r.GetAttachment(ctx, m.NodeName); err == nil && att.MachineID == m.ID {
			node = fmt.Sprintf("%s (attached %s, node UID %s)", m.NodeName, stamp(att.AttachedAt), att.NodeUID)
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	fmt.Fprintf(tw, "Machine\t%s\n", m.ID)
	fmt.Fprintf(tw, "Node\t%s\n", node)
	fmt.Fprintf(tw, "Profile\t%s\n", m.AcceleratorProfile)
	fmt.Fprintf(tw, "State\t%s for %s (since %s, version %d)\n", m.State, since(m.StateSince, now), stamp(m.StateSince), m.StateVersion)
	fmt.Fprintf(tw, "Host serial\t%s\n", dash(m.HostSerial))
	fmt.Fprintf(tw, "CSP\t%s\n", dash(strings.TrimSpace(strings.Join(nonEmpty(
		m.CSP, label("instance", m.CSPInstanceID), label("physical host", m.CSPPhysicalHost), label("zone", m.Zone)), " "))))
	fmt.Fprintf(tw, "Topology group\t%s\n", dash(m.TopologyGroupID))
	fmt.Fprintf(tw, "First seen\t%s\n", stamp(m.FirstSeen))
	hb := "never"
	if !m.LastHeartbeat.IsZero() {
		hb = fmt.Sprintf("%s (%s ago)", stamp(m.LastHeartbeat), since(m.LastHeartbeat, now))
	}
	fmt.Fprintf(tw, "Last heartbeat\t%s\n", hb)
	if err := tw.Flush(); err != nil {
		return err
	}

	devs, err := r.ListDevices(ctx, m.ID)
	if err != nil {
		return err
	}
	sort.Slice(devs, func(i, j int) bool { return devs[i].DeviceID < devs[j].DeviceID })
	section(w, "Devices", len(devs), 0)
	if len(devs) > 0 {
		tw = tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
		fmt.Fprintln(tw, "  DEVICE\tKIND\tSERIAL\tUUID\tPCI\tMODEL")
		for _, d := range devs {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\n", d.DeviceID, d.Kind, dash(d.Serial), dash(d.UUID), dash(d.PCIBusID), dash(d.Model))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	evs, err := r.ListEvents(ctx, store.EventFilter{MachineID: m.ID, Limit: limit})
	if err != nil {
		return err
	}
	section(w, "Events", len(evs), limit)
	if len(evs) > 0 {
		tw = tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
		fmt.Fprintln(tw, "  TIME\tSEVERITY\tSIGNATURE\tDEVICE\tCOUNT\tSOURCE\tMESSAGE")
		for _, e := range evs {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%d\t%s\t%s\n", stamp(e.Time), e.Severity, e.Signature, dash(e.DeviceID), e.BurstCount, e.Source, clip(e.Message, 72))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	trs, err := r.ListTransitions(ctx, m.ID, limit)
	if err != nil {
		return err
	}
	section(w, "Transitions", len(trs), limit)
	if len(trs) > 0 {
		tw = tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
		fmt.Fprintln(tw, "  TIME\tFROM\tTO\tRULE\tACTOR\tREASON")
		for _, t := range trs {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\n", stamp(t.Time), t.From, t.To, dash(t.RuleName), t.Actor, clip(t.Reason, 72))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	acts, err := r.ListRepairActions(ctx, store.ActionFilter{MachineID: m.ID})
	if err != nil {
		return err
	}
	sort.SliceStable(acts, func(i, j int) bool { return acts[i].CreatedAt.After(acts[j].CreatedAt) })
	section(w, "Repair actions", len(acts), 0)
	if len(acts) > 0 {
		tw = tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
		fmt.Fprintln(tw, "  CREATED\tACTION\tSTATUS\tRUNG\tRULE\tSIGNATURE\tTOOK\tERROR")
		for _, a := range acts {
			took := "-"
			if !a.FinishedAt.IsZero() {
				took = since(a.CreatedAt, a.FinishedAt)
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\n", stamp(a.CreatedAt), a.Action, a.Status, a.Rung, a.RuleName, a.Signature, took, clip(a.Error, 60))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	runs, err := r.ListPreflightRuns(ctx, m.ID, limit)
	if err != nil {
		return err
	}
	section(w, "Preflight runs", len(runs), limit)
	if len(runs) > 0 {
		tw = tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
		fmt.Fprintln(tw, "  STARTED\tRUN\tTRIGGER\tSUITE\tRESULT\tFAILED CHECKS")
		for _, run := range runs {
			results, err := r.ListPreflightResults(ctx, m.ID, run.RunID)
			if err != nil {
				return err
			}
			var failed []string
			for _, res := range results {
				if !res.Passed {
					failed = append(failed, res.CheckName+"/"+res.DeviceID)
				}
			}
			sort.Strings(failed)
			result := string(run.Result)
			if result == "" {
				result = "RUNNING"
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\n", stamp(run.StartedAt), run.RunID, run.Trigger, run.SuiteVersion, result, dash(strings.Join(failed, " ")))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	return nil
}

// section writes a heading: "Events (latest 20)", "Devices (8)", "Events (none)".
func section(w io.Writer, title string, n, limit int) {
	switch {
	case n == 0:
		fmt.Fprintf(w, "\n%s (none)\n", title)
	case limit > 0 && n >= limit:
		fmt.Fprintf(w, "\n%s (latest %d)\n", title, n)
	default:
		fmt.Fprintf(w, "\n%s (%d)\n", title, n)
	}
}

func dash(v string) string {
	if v == "" {
		return "-"
	}
	return v
}

func label(name, v string) string {
	if v == "" {
		return ""
	}
	return name + "=" + v
}

func nonEmpty(vs ...string) []string {
	var out []string
	for _, v := range vs {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// clip shortens a message to one line of at most n characters.
func clip(v string, n int) string {
	v = strings.Join(strings.Fields(v), " ")
	if r := []rune(v); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return dash(v)
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02T15:04:05Z")
}

// since formats the time from t to now as a short age: 42s, 5m03s, 3h12m,
// 4d2h.
func since(t, now time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := now.Sub(t).Round(time.Second)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
}
