package fake

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"
)

// State is the injected fault state of a fake node: what DCGM and NVML
// counters would say on real hardware.
type State struct {
	GPUs []GPUState `json:"gpus"`
	// Resets counts gpu_reset runs, so a test or the demo can see one
	// happened.
	Resets int64 `json:"resets"`
	// ComponentFaults are faults planted in the component preflight suite,
	// as its --inject-fault specs. They stay until cleared: no repair fixes
	// a bad core or DIMM.
	ComponentFaults []string  `json:"component_faults,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// GPUState is the injected state of one GPU.
type GPUState struct {
	// RowRemapPending is set by an injected Xid 63 and cleared by gpu_reset.
	RowRemapPending bool `json:"row_remap_pending"`
	// SDC makes the GPU compute wrong answers: the preflight matmul checksum
	// fails. A GPU reset does not fix it.
	SDC bool `json:"sdc"`
	// Missing takes the GPU out of the inventory, as if it had fallen off
	// the bus for good. A GPU reset does not bring it back.
	Missing bool `json:"missing"`
	// XidCounts counts injected Xids since the last reset, by number.
	XidCounts map[string]int64 `json:"xid_counts,omitempty"`
}

func newState() State { return State{GPUs: make([]GPUState, GPUCount)} }

// Faulty reports whether any flag is set on any GPU.
func (s State) Faulty() bool {
	for _, g := range s.GPUs {
		if g.RowRemapPending || g.SDC || g.Missing {
			return true
		}
	}
	return false
}

// State reads the injected state. A node with no state file is clean.
func (n *Node) State() (State, error) {
	s := newState()
	if err := n.readJSON(StateFile, &s); err != nil && !errors.Is(err, os.ErrNotExist) {
		return State{}, err
	}
	// Tolerate a hand-edited file with too few entries.
	for len(s.GPUs) < GPUCount {
		s.GPUs = append(s.GPUs, GPUState{})
	}
	s.GPUs = s.GPUs[:GPUCount]
	return s, nil
}

// update applies fn to the state under the node lock and writes it back.
func (n *Node) update(fn func(*State) error) error {
	return n.locked(func() error { return n.updateLocked(fn) })
}

func (n *Node) updateLocked(fn func(*State) error) error {
	s, err := n.State()
	if err != nil {
		return err
	}
	if err := fn(&s); err != nil {
		return err
	}
	s.UpdatedAt = n.now().UTC()
	return n.writeJSON(StateFile, s)
}

// InjectXid makes GPU gpu report an Xid: it appends an NVRM: Xid line to the
// synthetic kernel log, which the detector picks up, and updates the
// counters. Xid 63 also sets the GPU's row-remap-pending flag, as the real
// error does until the GPU is reset.
func (n *Node) InjectXid(gpu int, xidNum int64) error {
	if err := checkGPU(gpu); err != nil {
		return err
	}
	if xidNum < 0 {
		return fmt.Errorf("fake: Xid %d is not a valid Xid", xidNum)
	}
	return n.locked(func() error {
		id, err := n.ensureIdentityLocked()
		if err != nil {
			return err
		}
		err = n.updateLocked(func(s *State) error {
			g := &s.GPUs[gpu]
			if g.XidCounts == nil {
				g.XidCounts = map[string]int64{}
			}
			g.XidCounts[strconv.FormatInt(xidNum, 10)]++
			if xidNum == xidRowRemapPending {
				g.RowRemapPending = true
			}
			return nil
		})
		if err != nil {
			return err
		}
		return n.appendLog(kernelLine(n.now(), id.GPUs[gpu].PCIBusID, gpu, xidNum))
	})
}

// SetSDC plants or removes silent data corruption on a GPU.
func (n *Node) SetSDC(gpu int, on bool) error {
	return n.setFlag(gpu, func(g *GPUState) { g.SDC = on })
}

// SetMissing removes a GPU from the inventory, or puts it back.
func (n *Node) SetMissing(gpu int, on bool) error {
	return n.setFlag(gpu, func(g *GPUState) { g.Missing = on })
}

// SetRowRemapPending sets the pending-remap flag without logging an Xid 63:
// the polled twin of the Xid, for a remap recorded while nothing watched.
func (n *Node) SetRowRemapPending(gpu int, on bool) error {
	return n.setFlag(gpu, func(g *GPUState) { g.RowRemapPending = on })
}

func (n *Node) setFlag(gpu int, set func(*GPUState)) error {
	if err := checkGPU(gpu); err != nil {
		return err
	}
	return n.update(func(s *State) error {
		set(&s.GPUs[gpu])
		return nil
	})
}

// Clear removes every injected fault and counter. It leaves the identity and
// the kernel log alone.
func (n *Node) Clear() error {
	return n.update(func(s *State) error {
		resets := s.Resets
		*s = newState()
		s.Resets = resets
		return nil
	})
}

// resetGPUs is what gpu_reset does: clear the pending row remaps and the Xid
// counters on every GPU of the node. SDC and missing GPUs are untouched.
func (n *Node) resetGPUs() error {
	return n.update(func(s *State) error {
		for i := range s.GPUs {
			s.GPUs[i].RowRemapPending = false
			s.GPUs[i].XidCounts = nil
		}
		s.Resets++
		return nil
	})
}

// appendLog adds one line to the synthetic kernel log.
func (n *Node) appendLog(line string) error {
	f, err := os.OpenFile(n.LogPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("fake: %w", err)
	}
	if _, err := f.WriteString(line + "\n"); err != nil {
		f.Close()
		return fmt.Errorf("fake: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("fake: %w", err)
	}
	return nil
}

const xidRowRemapPending = 63

// xidText is what the driver prints after the Xid number, per Xid. Errors a
// process triggers name it; hardware errors have no process.
var xidText = map[int64]struct {
	app  bool
	text string
}{
	13:  {true, "Graphics SM Warp Exception on (GPC 0, TPC 1, SM 0): Out Of Range Address"},
	31:  {true, "Ch 00000013, intr 10000000. MMU Fault: ENGINE GRAPHICS GPCCLIENT_T1_0 faulted @ 0x7f2a_1c000000. Fault is of type FAULT_PDE ACCESS_TYPE_VIRT_READ"},
	43:  {true, "Ch 00000008"},
	45:  {true, "Ch 00000013"},
	48:  {false, "An uncorrectable double bit error (DBE) has been detected on GPU in the framebuffer at physAddr 0x3f812a000 partition 5, subpartition 0."},
	63:  {false, "Row Remapper: New row marked for remapping, reset gpu to activate."},
	64:  {false, "Row Remapper: Failed to remap row in bank 3."},
	74:  {false, "NVLink: fatal error detected on link 2(0x10000, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0)"},
	79:  {false, "GPU has fallen off the bus."},
	92:  {false, "High single-bit ECC error rate detected."},
	94:  {true, "Contained: SBE (0x0000000000000000 0x0000000000000000)"},
	95:  {false, "Uncontained: LTC TAG (0x2,0x0). physAddr: 0x2d0a54c80 RST: Yes, D-RST: No"},
	119: {false, "Timeout after 6s of waiting for RPC response from GPU%d GSP! Expected function 76 (GSP_RM_CONTROL) (0x20800a4c 0x4)."},
	120: {false, "GSP Error: Task Fault"},
}

// kernelLine formats one log line the way journald prints kernel messages
// with a precise ISO timestamp, so the line carries its own wall-clock time:
//
//	2026-12-10T16:05:27.123456-08:00 host kernel: NVRM: Xid (PCI:0000:3b:00): 79, pid='<unknown>', name=<unknown>, GPU has fallen off the bus.
func kernelLine(at time.Time, pciBusID string, gpu int, xidNum int64) string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "fake"
	}
	// The driver logs the address without the function suffix.
	pci := pciBusID
	if len(pci) > 2 && pci[len(pci)-2] == '.' {
		pci = pci[:len(pci)-2]
	}
	prefix := fmt.Sprintf("%s %s kernel: NVRM: Xid (PCI:%s): %d", at.Format("2006-01-02T15:04:05.000000Z07:00"), host, pci, xidNum)
	if xidNum == 154 {
		return prefix + ", GPU recovery action changed from 0x0 (None) to 0x2 (Node Reboot Required)"
	}
	t, ok := xidText[xidNum]
	if !ok {
		return prefix + ", pid='<unknown>', name=<unknown>, 2059c4e8 00000000 00000000 2037d1bc"
	}
	text := t.text
	if xidNum == 119 {
		text = fmt.Sprintf(text, gpu)
	}
	if t.app {
		return prefix + ", pid=4242, name=python3, " + text
	}
	return prefix + ", pid='<unknown>', name=<unknown>, " + text
}

// SetComponentFault plants (or with on false removes) a component preflight
// fault.
func (n *Node) SetComponentFault(spec string, on bool) error {
	return n.update(func(s *State) error {
		kept := s.ComponentFaults[:0]
		for _, f := range s.ComponentFaults {
			if f != spec {
				kept = append(kept, f)
			}
		}
		if on {
			kept = append(kept, spec)
		}
		s.ComponentFaults = kept
		return nil
	})
}
