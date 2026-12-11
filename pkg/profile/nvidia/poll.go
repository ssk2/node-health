package nvidia

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/profile"
)

// Signatures of the polled GPU checks (docs/DESIGN.md, "GPU: polled
// health"). The seeded policy has no rule for them yet, so they follow the
// severity default: HARD quarantines, SOFT degrades.
const (
	// SigGPUMissing: a registered GPU is not listed by nvidia-smi.
	SigGPUMissing events.Signature = "gpu:missing"
	// SigSMIUnresponsive: nvidia-smi hung past the timeout or failed.
	SigSMIUnresponsive events.Signature = "gpu:smi_unresponsive"
	// SigRowRemapPending and SigRowRemapFailure are the polled twins of Xid
	// 63 and 64: they catch a remap recorded while node-monitor was down.
	SigRowRemapPending events.Signature = "gpu:row_remap_pending"
	SigRowRemapFailure events.Signature = "gpu:row_remap_failure"
	// SigECCUncorrected and SigECCCorrected: an ECC error counter rose.
	SigECCUncorrected events.Signature = "gpu:ecc_uncorrected"
	SigECCCorrected   events.Signature = "gpu:ecc_corrected"
	// Clock event reasons that point at cooling or power delivery.
	SigHWSlowdown        events.Signature = "gpu:hw_slowdown"
	SigHWThermalSlowdown events.Signature = "gpu:hw_thermal_slowdown"
	SigHWPowerBrake      events.Signature = "gpu:hw_power_brake"
	// SigTemperatureHigh: the GPU temperature crossed the limit.
	SigTemperatureHigh events.Signature = "gpu:temperature_high"
)

// tempHysteresis is how far below the limit the temperature must fall before
// gpu:temperature_high can be raised again.
const tempHysteresis = 5

// SMIPoll is the polled detector. On an interval it asks nvidia-smi for each
// GPU's ECC counters, row remap state, temperature and throttle reasons, and
// compares the GPUs listed with the registered inventory.
//
// It emits on a change only: a condition raises one event when it becomes
// true and can raise another only after it has been seen false again; a
// counter raises one event each time it is seen higher than before. The
// first poll is the baseline for counters, but a condition that is already
// true then (a remap left pending while node-monitor was down) is raised.
// A field nvidia-smi reports as unknown changes nothing.
type SMIPoll struct{ sys *System }

func (d *SMIPoll) Name() string { return DetectorSMIPoll }

// Run polls until ctx is cancelled. It returns an error if the first poll
// cannot be made: nvidia-smi is not there or cannot reach the driver. After
// that a failed poll is an event (gpu:smi_unresponsive), not an exit.
func (d *SMIPoll) Run(ctx context.Context, emit profile.Emit) error {
	p := newPoller(d.sys)
	if err := p.cycle(ctx, emit); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("nvidia: smi-poll detector cannot start: %w", err)
	}
	t := time.NewTicker(d.sys.pollInterval())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			_ = p.cycle(ctx, emit)
		}
	}
}

// poller is the state between polls.
type poller struct {
	sys     *System
	started bool
	// raised holds the conditions that are currently true, by device and
	// signature.
	raised map[string]bool
	// counters holds the last value of each counter, by GPU UUID and name.
	counters map[string]int64
}

func newPoller(s *System) *poller {
	return &poller{sys: s, raised: map[string]bool{}, counters: map[string]int64{}}
}

// cycle is one poll. It returns an error only before the first good poll.
func (p *poller) cycle(ctx context.Context, emit profile.Emit) error {
	s := p.sys
	health, lost, err := s.QueryHealth(ctx)
	if err != nil {
		if !p.started || ctx.Err() != nil {
			return err
		}
		reason := "error"
		if errors.Is(err, ErrSMITimeout) {
			reason = "timeout"
		}
		p.raise(emit, "", SigSMIUnresponsive, events.Hard, "nvidia-smi is not answering: "+err.Error(),
			map[string]any{"reason": reason})
		return nil
	}
	p.started = true
	p.clear("", SigSMIUnresponsive)

	reg := s.Registered()
	p.missing(emit, reg, health, lost)
	for _, h := range health {
		dev, ok := reg.DeviceFor(h.UUID, h.PCIBusID)
		if !ok {
			dev = DeviceID(h.Index)
		}
		p.gpu(emit, dev, h)
	}

	remaps, err := s.QueryRemappedRows(ctx)
	if err != nil {
		s.log().Warn("smi-poll: the remapped rows query failed; skipped this poll", "err", err)
		return nil
	}
	for _, r := range remaps {
		dev, ok := reg.DeviceFor(r.UUID, r.PCIBusID)
		if !ok {
			for _, h := range health {
				if h.UUID == r.UUID {
					dev, ok = DeviceID(h.Index), true
				}
			}
		}
		if !ok {
			continue
		}
		attrs := map[string]any{"uuid": r.UUID}
		if r.Correctable.OK {
			attrs["remapped_correctable"] = r.Correctable.V
		}
		if r.Uncorrectable.OK {
			attrs["remapped_uncorrectable"] = r.Uncorrectable.V
		}
		p.condition(emit, dev, SigRowRemapPending, events.Soft, r.Pending,
			"Row remap pending: reset the GPU to activate it", attrs)
		p.condition(emit, dev, SigRowRemapFailure, events.Hard, r.Failure,
			"Row remap failure: the bank is out of spare rows", attrs)
	}
	return nil
}

// missing raises gpu:missing for each registered GPU that is not listed.
// With no registered inventory it can only compare the count.
func (p *poller) missing(emit profile.Emit, reg *Inventory, health []Health, lost []string) {
	listed := map[string]bool{}
	for _, h := range health {
		listed[h.UUID] = true
	}
	if reg == nil {
		want := p.sys.expectedGPUs()
		p.condition(emit, "", SigGPUMissing, events.Hard, OptBool{V: len(health) < want, OK: true},
			fmt.Sprintf("nvidia-smi lists %d GPUs, expected %d", len(health), want),
			map[string]any{"visible": len(health), "expected": want, "lost_pci": lost})
		return
	}
	for _, g := range reg.GPUs {
		p.condition(emit, DeviceID(g.Index), SigGPUMissing, events.Hard, OptBool{V: !listed[g.UUID], OK: true},
			fmt.Sprintf("GPU %s (serial %s) is not listed by nvidia-smi", g.PCIBusID, g.Serial),
			map[string]any{"uuid": g.UUID, "serial": g.Serial, "pci_bus_id": g.PCIBusID,
				"visible": len(health), "registered": len(reg.GPUs), "lost_pci": lost})
	}
}

// gpu applies one GPU's health row.
func (p *poller) gpu(emit profile.Emit, dev string, h Health) {
	base := map[string]any{"uuid": h.UUID}
	p.condition(emit, dev, SigHWSlowdown, events.Soft, h.HWSlowdown, "Clocks reduced: hardware slowdown", base)
	p.condition(emit, dev, SigHWThermalSlowdown, events.Soft, h.HWThermal, "Clocks reduced: hardware thermal slowdown", base)
	p.condition(emit, dev, SigHWPowerBrake, events.Soft, h.HWPowerBrake, "Clocks reduced: hardware power brake", base)

	if h.Temp.OK {
		limit := p.sys.tempLimit()
		switch {
		case h.Temp.V >= limit:
			p.raise(emit, dev, SigTemperatureHigh, events.Soft,
				fmt.Sprintf("GPU temperature %d C is at or over the limit of %d C", h.Temp.V, limit),
				map[string]any{"uuid": h.UUID, "temperature_c": h.Temp.V, "limit_c": limit})
		case h.Temp.V < limit-tempHysteresis:
			p.clear(dev, SigTemperatureHigh)
		}
	}

	p.counter(emit, dev, h.UUID, SigECCUncorrected, events.Soft, "Uncorrected ECC errors",
		h.UncorrectedVolatile, h.UncorrectedAggregate)
	p.counter(emit, dev, h.UUID, SigECCCorrected, events.Info, "Corrected ECC errors",
		h.CorrectedVolatile, h.CorrectedAggregate)
}

// counter emits one event if the volatile or the aggregate count is higher
// than at the last poll. A lower value (the volatile count restarts when the
// driver is reloaded) is a new baseline. An unknown value is skipped.
func (p *poller) counter(emit profile.Emit, dev, uuid string, sig events.Signature, sev events.Severity, what string, volatile, aggregate OptInt) {
	attrs := map[string]any{"uuid": uuid}
	var delta int64
	for _, c := range []struct {
		name string
		v    OptInt
	}{{"volatile", volatile}, {"aggregate", aggregate}} {
		if !c.v.OK {
			continue
		}
		key := uuid + "|" + string(sig) + "|" + c.name
		prev, had := p.counters[key]
		p.counters[key] = c.v.V
		attrs[c.name] = c.v.V
		if had && c.v.V > prev {
			delta = max(delta, c.v.V-prev)
		}
	}
	if delta == 0 {
		return
	}
	attrs["delta"] = delta
	emit(p.event(dev, sig, sev, fmt.Sprintf("%s rose by %d", what, delta), attrs))
}

// condition raises or clears by a flag; an unknown flag does neither.
func (p *poller) condition(emit profile.Emit, dev string, sig events.Signature, sev events.Severity, on OptBool, msg string, attrs map[string]any) {
	switch {
	case !on.OK:
	case on.V:
		p.raise(emit, dev, sig, sev, msg, attrs)
	default:
		p.clear(dev, sig)
	}
}

func (p *poller) raise(emit profile.Emit, dev string, sig events.Signature, sev events.Severity, msg string, attrs map[string]any) {
	key := dev + "|" + string(sig)
	if p.raised[key] {
		return
	}
	p.raised[key] = true
	emit(p.event(dev, sig, sev, msg, attrs))
}

func (p *poller) clear(dev string, sig events.Signature) { delete(p.raised, dev+"|"+string(sig)) }

func (p *poller) event(dev string, sig events.Signature, sev events.Severity, msg string, attrs map[string]any) events.Event {
	copied := make(map[string]any, len(attrs))
	for k, v := range attrs {
		copied[k] = v
	}
	return events.Event{
		Time:       p.sys.now().UTC(),
		Signature:  sig,
		Severity:   sev,
		DeviceID:   dev,
		BurstCount: 1,
		Message:    msg,
		Attributes: copied,
	}
}
