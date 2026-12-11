package nvidia

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/profile/xid"
)

// Failure names: the <failure> in a preflight:<failure> event signature.
// FailureInventory and FailureRowRemap are the fake profile's names for the
// equivalent checks, so one set of policy rules serves both.
const (
	FailureInventory        = "inventory_mismatch"
	FailureRowRemap         = "row_remap_pending"
	FailureRowRemapFailed   = "row_remap_failure"
	FailureECCUncorrected   = "ecc_uncorrected"
	FailureDriverUnreadable = "driver_version_unreadable"
	FailureDriverMismatch   = "driver_version_mismatch"
	FailureCUDAUnreadable   = "cuda_version_unreadable"
	FailureECCDisabled      = "ecc_disabled"
	FailurePersistenceMode  = "persistence_mode_unexpected"
	FailureComputeMode      = "compute_mode_unexpected"
	FailureXidLogged        = "xid_logged"
)

// suite is preflight suite v1: the correctness checks that need no test
// workload. Which checks run is System.Checks (DefaultChecks unless the
// deployment names its own list).
type suite struct{ sys *System }

func (s suite) Version() string { return SuiteVersion }

func (s suite) Checks() []profile.Check {
	known := map[string]func(context.Context, *System) ([]profile.CheckResult, error){
		CheckInventory:   checkInventory,
		CheckRowRemapECC: checkRowRemapECC,
		CheckDriver:      checkDriver,
		CheckXidClean:    checkXidClean,
	}
	var out []profile.Check
	for _, name := range s.sys.checks() {
		run, ok := known[name]
		if !ok {
			// matmul_checksum, the other design checks that are not built
			// yet, and any name the deployment got wrong.
			run = notImplemented(name)
		}
		out = append(out, check{name: name, sys: s.sys, run: run})
	}
	return out
}

type check struct {
	name string
	sys  *System
	run  func(context.Context, *System) ([]profile.CheckResult, error)
}

func (c check) Name() string { return c.name }

func (c check) Run(ctx context.Context) ([]profile.CheckResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.run(ctx, c.sys)
}

// notImplemented is the slot of a check that does not exist yet. It makes
// the run an ERROR, so a suite that names it cannot pass.
func notImplemented(name string) func(context.Context, *System) ([]profile.CheckResult, error) {
	return func(context.Context, *System) ([]profile.CheckResult, error) {
		return nil, fmt.Errorf("nvidia: check %s: %w", name, profile.ErrNotImplemented)
	}
}

func ptr(v float64) *float64 { return &v }

// device returns the registered ID of a GPU, or the ID from its current
// index when there is no registered inventory to look in.
func device(reg *Inventory, uuid, pci string, index int) string {
	if dev, ok := reg.DeviceFor(uuid, pci); ok {
		return dev
	}
	return DeviceID(index)
}

// checkInventory passes if nvidia-smi lists exactly the expected number of
// GPUs, each of the manifest's model, and their serials are the ones
// node-monitor registered. It is a node-level check: one result.
func checkInventory(ctx context.Context, s *System) ([]profile.CheckResult, error) {
	l, err := s.ListGPUs(ctx)
	if err != nil {
		return nil, err
	}
	visible := l.Visible()
	want := s.expectedGPUs()
	r := profile.CheckResult{
		DeviceID:  events.NodeLevelDevice,
		Value:     ptr(float64(len(visible))),
		Threshold: ptr(float64(want)),
		Unit:      "gpus",
		Details:   map[string]any{"model": s.expectedModel()},
	}
	var problems []string
	if len(visible) != want {
		problems = append(problems, fmt.Sprintf("%d GPUs visible, want %d", len(visible), want))
	}
	if n := len(l.GPUs) - len(visible) + len(l.LostPCI); n > 0 {
		problems = append(problems, fmt.Sprintf("%d GPUs listed but not readable", n))
		r.Details["lost_pci"] = l.LostPCI
	}
	var wrongModel []string
	seen := map[string]bool{}
	for _, g := range visible {
		if g.Model != s.expectedModel() {
			wrongModel = append(wrongModel, fmt.Sprintf("%s: %s", DeviceID(g.Index), g.Model))
		}
		serial := g.Serial
		if serial == "" {
			serial = g.UUID // as the inventory registers it
		}
		seen[serial] = true
	}
	if len(wrongModel) > 0 {
		problems = append(problems, "unexpected GPU model")
		r.Details["wrong_model"] = wrongModel
	}
	if reg := s.Registered(); reg != nil {
		var missing, unexpected []string
		for _, g := range reg.GPUs {
			if !seen[g.Serial] {
				missing = append(missing, DeviceID(g.Index)+" "+g.Serial)
			}
		}
		known := reg.serials()
		for serial := range seen {
			if !known[serial] {
				unexpected = append(unexpected, serial)
			}
		}
		sort.Strings(unexpected)
		if len(missing) > 0 {
			problems = append(problems, "registered GPUs missing")
			r.Details["missing"] = missing
		}
		if len(unexpected) > 0 {
			problems = append(problems, "GPUs that are not registered")
			r.Details["unexpected"] = unexpected
		}
		r.Details["registered"] = len(reg.GPUs)
	} else {
		// node-monitor has not registered yet, or the state directory is
		// not shared with this pod. The count and model still hold.
		r.Details["registered"] = "unknown: no inventory file in the state directory"
	}
	r.Passed = len(problems) == 0
	if !r.Passed {
		r.Failure = FailureInventory
		r.Details["problems"] = problems
	}
	return []profile.CheckResult{r}, nil
}

// checkRowRemapECC fails each GPU with a row remap failure, a pending row
// remap, or more volatile uncorrected ECC errors than the threshold. A value
// nvidia-smi cannot report is noted and does not fail the GPU.
func checkRowRemapECC(ctx context.Context, s *System) ([]profile.CheckResult, error) {
	health, _, err := s.QueryHealth(ctx)
	if err != nil {
		return nil, err
	}
	remaps, err := s.QueryRemappedRows(ctx)
	if err != nil {
		return nil, err
	}
	byUUID := map[string]Remap{}
	for _, r := range remaps {
		byUUID[r.UUID] = r
	}
	reg := s.Registered()
	limit := s.ECCUncorrectedMax
	var out []profile.CheckResult
	for _, h := range health {
		r := profile.CheckResult{
			DeviceID:  device(reg, h.UUID, h.PCIBusID, h.Index),
			Passed:    true,
			Value:     ptr(0),
			Threshold: ptr(0),
			Unit:      "rows",
			Details:   map[string]any{"uuid": h.UUID},
		}
		var unknown []string
		note := func(name string, v OptInt) {
			if v.OK {
				r.Details[name] = v.V
			} else {
				unknown = append(unknown, name)
			}
		}
		rm, hasRemap := byUUID[h.UUID]
		if !hasRemap {
			unknown = append(unknown, "remapped_rows")
		} else {
			note("remapped_correctable", rm.Correctable)
			note("remapped_uncorrectable", rm.Uncorrectable)
			if !rm.Pending.OK {
				unknown = append(unknown, "remap_pending")
			}
			if !rm.Failure.OK {
				unknown = append(unknown, "remap_failure")
			}
		}
		note("ecc_uncorrected_volatile", h.UncorrectedVolatile)
		note("ecc_uncorrected_aggregate", h.UncorrectedAggregate)
		switch {
		case rm.Failure.OK && rm.Failure.V:
			r.Passed, r.Failure, r.Value = false, FailureRowRemapFailed, ptr(1)
		case rm.Pending.OK && rm.Pending.V:
			r.Passed, r.Failure, r.Value = false, FailureRowRemap, ptr(1)
		case h.UncorrectedVolatile.OK && h.UncorrectedVolatile.V > limit:
			r.Passed, r.Failure = false, FailureECCUncorrected
			r.Value, r.Threshold, r.Unit = ptr(float64(h.UncorrectedVolatile.V)), ptr(float64(limit)), "errors"
		}
		if len(unknown) > 0 {
			r.Details["unknown"] = unknown
		}
		out = append(out, r)
	}
	return out, nil
}

// checkDriver has one result per GPU (driver version readable, the same on
// every GPU and equal to the golden version if one is set; ECC on;
// persistence and compute mode as expected) and one for the node (the CUDA
// version is readable). A mode nvidia-smi cannot report is noted and does
// not fail the GPU.
func checkDriver(ctx context.Context, s *System) ([]profile.CheckResult, error) {
	infos, err := s.QueryDriver(ctx)
	if err != nil {
		return nil, err
	}
	reg := s.Registered()
	golden := s.DriverVersion
	if golden == "" {
		// No golden version: every GPU must agree with the first that
		// reports one.
		for _, d := range infos {
			if d.Driver != "" {
				golden = d.Driver
				break
			}
		}
	}
	var out []profile.CheckResult
	for _, d := range infos {
		r := profile.CheckResult{
			DeviceID: device(reg, d.UUID, "", d.Index),
			Passed:   true,
			Details: map[string]any{
				"driver_version": d.Driver, "vbios_version": d.VBIOS, "persistence_mode": d.PersistenceMode,
				"compute_mode": d.ComputeMode, "ecc_mode": d.ECCMode,
			},
		}
		var failures []string
		switch {
		case d.Driver == "":
			failures = append(failures, FailureDriverUnreadable)
		case d.Driver != golden:
			failures = append(failures, FailureDriverMismatch)
			r.Details["want_driver_version"] = golden
		}
		if d.ECCMode != "" && !strings.EqualFold(d.ECCMode, "Enabled") {
			failures = append(failures, FailureECCDisabled)
		}
		if want := s.persistenceMode(); want != anyValue && d.PersistenceMode != "" && !strings.EqualFold(d.PersistenceMode, want) {
			failures = append(failures, FailurePersistenceMode)
			r.Details["want_persistence_mode"] = want
		}
		if want := s.computeMode(); want != anyValue && d.ComputeMode != "" && !strings.EqualFold(d.ComputeMode, want) {
			failures = append(failures, FailureComputeMode)
			r.Details["want_compute_mode"] = want
		}
		if len(failures) > 0 {
			// One result per device: the first failure names it, the rest
			// are in the details.
			r.Passed, r.Failure = false, failures[0]
			r.Details["failures"] = failures
		}
		out = append(out, r)
	}

	node := profile.CheckResult{DeviceID: events.NodeLevelDevice, Passed: true, Details: map[string]any{"gpus": len(infos)}}
	cuda, err := s.CUDAVersion(ctx)
	switch {
	case errors.Is(err, ErrSMINotFound), errors.Is(err, ErrSMITimeout):
		return nil, err
	case err != nil:
		node.Passed, node.Failure = false, FailureCUDAUnreadable
		node.Details["error"] = err.Error()
	default:
		node.Details["cuda_version"] = cuda
	}
	if len(infos) == 0 {
		node.Passed, node.Failure = false, FailureDriverUnreadable
		node.Details["error"] = "nvidia-smi lists no GPU"
	}
	return append(out, node), nil
}

// checkXidClean fails each GPU that has a HARD or SOFT Xid in the kernel
// log since the boot, or since the last real GPU reset if that is later.
// It is what catches an Xid logged before node-monitor started: the kmsg
// detector begins at the end of the log.
//
// Limits, stated in each result's details: the log is a ring buffer, so on
// a node that has logged a lot the early records are gone (log_truncated);
// and if the boot time cannot be read, records cannot be dated and the
// window is the whole buffer.
func checkXidClean(ctx context.Context, s *System) ([]profile.CheckResult, error) {
	log, err := s.ReadXids(ctx)
	if err != nil {
		return nil, fmt.Errorf("nvidia: xid_clean cannot read the kernel log: %w", err)
	}
	since := s.lastReset()
	reg := s.Registered()
	byDevice := map[string][]map[string]any{}
	for _, x := range log.Xids {
		sev := x.Line.Severity()
		if sev != events.Hard && sev != events.Soft {
			continue // an application's error, or a follow-on
		}
		if !since.IsZero() && !x.At.IsZero() && !x.At.After(since) {
			continue
		}
		dev, ok := reg.DeviceFor("", x.Line.PCIBusID)
		if !ok {
			dev = events.NodeLevelDevice
		}
		entry := map[string]any{"xid": x.Line.Xid, "severity": string(sev), "pci_bus_id": x.Line.PCIBusID,
			"meaning": xid.Lookup(x.Line.Xid).Meaning, "kmsg_seq": x.Seq}
		if !x.At.IsZero() {
			entry["time"] = x.At.Format(time.RFC3339)
		}
		byDevice[dev] = append(byDevice[dev], entry)
	}
	// One result per registered GPU, plus the node for Xids on a PCI
	// address that is not a registered GPU. With no registered inventory
	// everything is on the node.
	devices := []string{}
	if reg != nil {
		for _, g := range reg.GPUs {
			devices = append(devices, DeviceID(g.Index))
		}
	}
	if len(byDevice[events.NodeLevelDevice]) > 0 || len(devices) == 0 {
		devices = append(devices, events.NodeLevelDevice)
	}
	var out []profile.CheckResult
	for _, dev := range devices {
		found := byDevice[dev]
		r := profile.CheckResult{
			DeviceID:  dev,
			Passed:    len(found) == 0,
			Value:     ptr(float64(len(found))),
			Threshold: ptr(0),
			Unit:      "xids",
			Details:   map[string]any{"log_truncated": log.Truncated},
		}
		if !since.IsZero() {
			r.Details["since"] = since.Format(time.RFC3339)
		}
		if !r.Passed {
			r.Failure = FailureXidLogged
			r.Details["xids"] = found
		}
		out = append(out, r)
	}
	return out, nil
}

// lastReset returns the time of the last real GPU reset, or zero.
func (s *System) lastReset() time.Time {
	if s.StateDir == "" {
		return time.Time{}
	}
	b, err := os.ReadFile(filepath.Join(s.StateDir, ResetFile))
	if err != nil {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(b)))
	if err != nil {
		return time.Time{}
	}
	return t
}
