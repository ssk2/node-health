package nvidia

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/profile/xid"
	"github.com/ssk2/node-health/pkg/store"
)

// Files in the state directory.
const (
	// InventoryFile is the inventory node-monitor last registered.
	InventoryFile = "inventory.json"
	// ResetFile holds the time of the last real GPU reset.
	ResetFile = "last_gpu_reset"
)

// CSPGCE is the CSP name registered for a GCE VM. It matches the "gcp"
// value of NODE_HEALTH_CSP.
const CSPGCE = "gcp"

// Inventory is the hardware node-monitor registered for this node. It is
// kept in memory and in InventoryFile, for three reasons:
//
//   - A GPU that falls off the bus must not change the machine's identity.
//     The identity of a cloud VM is its set of GPU serials, so a registration
//     made from the 7 GPUs still listed would be a new machine. While what
//     nvidia-smi lists is a subset of what was registered, on the same
//     physical host, the registered inventory stands; smi-poll reports the
//     missing GPU.
//   - Device IDs must stay put. nvidia-smi numbers the GPUs it can see, so
//     when gpu2 is lost the old gpu3 becomes index 2. Events and results
//     name a GPU by the ID it was registered with, found by UUID.
//   - The preflight Job and action Jobs are other processes with no store
//     access in a check or action; the file is how they learn the registered
//     serials.
type Inventory struct {
	NodeName     string    `json:"node_name"`
	HostSerial   string    `json:"host_serial"`
	CSP          string    `json:"csp,omitempty"`
	InstanceID   string    `json:"csp_instance_id,omitempty"`
	PhysicalHost string    `json:"csp_physical_host,omitempty"`
	Zone         string    `json:"zone,omitempty"`
	GPUs         []GPU     `json:"gpus"`
	SavedAt      time.Time `json:"saved_at"`
}

// DeviceFor returns the registered device ID of a GPU, by UUID and failing
// that by PCI address (which may be the short form of an Xid line).
func (inv *Inventory) DeviceFor(uuid, pciBusID string) (string, bool) {
	if inv == nil {
		return "", false
	}
	if uuid != "" {
		for _, g := range inv.GPUs {
			if g.UUID == uuid {
				return DeviceID(g.Index), true
			}
		}
	}
	if pciBusID != "" {
		for _, g := range inv.GPUs {
			if xid.SamePCIDevice(g.PCIBusID, pciBusID) {
				return DeviceID(g.Index), true
			}
		}
	}
	return "", false
}

func (inv *Inventory) serials() map[string]bool {
	out := map[string]bool{}
	if inv != nil {
		for _, g := range inv.GPUs {
			out[g.Serial] = true
		}
	}
	return out
}

func (inv *Inventory) registration() store.Registration {
	r := store.Registration{
		AcceleratorProfile: Name,
		HostSerial:         inv.HostSerial,
		CSP:                inv.CSP,
		CSPInstanceID:      inv.InstanceID,
		CSPPhysicalHost:    inv.PhysicalHost,
		Zone:               inv.Zone,
		TopologyGroupID:    inv.PhysicalHost,
		NodeName:           inv.NodeName,
	}
	for _, g := range inv.GPUs {
		r.Devices = append(r.Devices, store.Device{
			DeviceID: DeviceID(g.Index),
			Kind:     events.DeviceGPU,
			Serial:   g.Serial,
			UUID:     g.UUID,
			PCIBusID: g.PCIBusID,
			Model:    g.Model,
		})
	}
	return r
}

// Registered returns the inventory node-monitor last registered: the one in
// memory, or else the one in the state directory. It returns nil when there
// is none.
func (s *System) Registered() *Inventory {
	s.invMu.Lock()
	defer s.invMu.Unlock()
	return s.registeredLocked()
}

func (s *System) registeredLocked() *Inventory {
	if s.inv != nil {
		return s.inv
	}
	if s.StateDir == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(s.StateDir, InventoryFile))
	if err != nil {
		return nil
	}
	var inv Inventory
	if err := json.Unmarshal(b, &inv); err != nil || len(inv.GPUs) == 0 {
		s.log().Warn("ignoring an unreadable inventory file", "dir", s.StateDir, "err", err)
		return nil
	}
	return &inv
}

// Inventory returns what node-monitor registers for this node: the GPUs
// nvidia-smi lists, the DMI host serial and, on GCE, the instance from the
// metadata server. See Inventory (the type) for how a missing GPU is kept
// from looking like new hardware.
func (s *System) Inventory(ctx context.Context, nodeName string) (store.Registration, error) {
	s.invMu.Lock()
	defer s.invMu.Unlock()
	now := s.now()
	if s.inv != nil && s.invNode == nodeName && now.Sub(s.invAt) < s.inventoryTTL() {
		return s.inv.registration(), nil
	}
	prev := s.registeredLocked()

	listing, err := s.ListGPUs(ctx)
	if err != nil {
		if prev == nil {
			return store.Registration{}, fmt.Errorf("nvidia: inventory: %w", err)
		}
		// The driver or nvidia-smi is not answering. That is smi-poll's to
		// report; the hardware is still what was registered.
		s.log().Warn("inventory: nvidia-smi failed; keeping the registered inventory", "err", err)
		return s.keepLocked(prev, nodeName, now), nil
	}
	live, err := s.liveInventory(ctx, nodeName, listing, prev)
	if err != nil {
		return store.Registration{}, err
	}
	if prev != nil && sameHardware(prev, live) {
		// Refresh what can change under the same hardware.
		if prev.InstanceID != live.InstanceID || prev.Zone != live.Zone || prev.HostSerial != live.HostSerial {
			prev.InstanceID, prev.Zone, prev.HostSerial = live.InstanceID, live.Zone, live.HostSerial
			prev.NodeName = "" // force a save
		}
		return s.keepLocked(prev, nodeName, now), nil
	}
	if len(live.GPUs) == 0 {
		return store.Registration{}, errors.New("nvidia: inventory: nvidia-smi lists no readable GPU")
	}
	if prev != nil {
		s.log().Warn("inventory: the hardware under this node changed",
			"old_gpus", len(prev.GPUs), "gpus", len(live.GPUs), "old_host", prev.PhysicalHost, "host", live.PhysicalHost)
	}
	live.SavedAt = now.UTC()
	s.inv, s.invAt, s.invNode = live, now, nodeName
	s.saveLocked(live)
	return live.registration(), nil
}

func (s *System) keepLocked(inv *Inventory, nodeName string, now time.Time) store.Registration {
	changed := s.inv == nil || inv.NodeName != nodeName
	inv.NodeName = nodeName
	s.inv, s.invAt, s.invNode = inv, now, nodeName
	if changed {
		s.saveLocked(inv)
	}
	return inv.registration()
}

// sameHardware reports whether what is listed now is the registered machine,
// possibly with GPUs missing: no GPU that was not registered, at least one
// that was, and the same physical host.
func sameHardware(prev, live *Inventory) bool {
	if prev.CSP != live.CSP || prev.PhysicalHost != live.PhysicalHost {
		return false
	}
	if prev.CSP == "" && prev.HostSerial != live.HostSerial {
		return false
	}
	known := prev.serials()
	for _, g := range live.GPUs {
		if !known[g.Serial] {
			return false
		}
	}
	// With no GPU listed there is nothing to say the hardware changed.
	return true
}

// liveInventory builds the inventory from what the node reports now.
func (s *System) liveInventory(ctx context.Context, nodeName string, l Listing, prev *Inventory) (*Inventory, error) {
	inv := &Inventory{NodeName: nodeName, HostSerial: s.dmi("product_serial")}
	for _, g := range l.Visible() {
		if g.Serial == "" {
			// Some platforms do not expose the board serial. The UUID is
			// also fixed to the hardware, so it stands in.
			g.Serial = g.UUID
		}
		inv.GPUs = append(inv.GPUs, g)
	}
	sort.Slice(inv.GPUs, func(i, j int) bool { return inv.GPUs[i].Index < inv.GPUs[j].Index })

	var inst CloudInstance
	var onCloud bool
	var err error
	if s.Metadata != nil {
		inst, onCloud, err = s.Metadata.Instance(ctx)
	}
	switch {
	case err == nil && onCloud:
		inv.CSP, inv.InstanceID, inv.PhysicalHost, inv.Zone = inst.CSP, inst.InstanceID, inst.PhysicalHost, inst.Zone
	case prev != nil && prev.CSP != "":
		// Registered as a cloud VM and the metadata server is not answering
		// now. Do not let that turn the machine into a bare-metal one.
		inv.CSP, inv.InstanceID, inv.PhysicalHost, inv.Zone = prev.CSP, prev.InstanceID, prev.PhysicalHost, prev.Zone
	case s.dmiSaysGCE():
		// A GCE VM whose metadata server cannot be reached must not be
		// registered by its virtual DMI serial: retry instead.
		return nil, fmt.Errorf("nvidia: inventory: this is a GCE VM but the metadata server is not answering (err: %v)", err)
	case err != nil:
		return nil, fmt.Errorf("nvidia: inventory: metadata server: %w", err)
	}
	if inv.CSP == "" && inv.HostSerial == "" {
		return nil, fmt.Errorf("nvidia: inventory: no host serial in %s and not on a cloud VM", s.DMIDir)
	}
	return inv, nil
}

// dmi reads one DMI attribute of the host, or "" if it cannot be read
// (product_serial is readable by root only).
func (s *System) dmi(name string) string {
	if s.DMIDir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(s.DMIDir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (s *System) dmiSaysGCE() bool {
	return strings.Contains(s.dmi("product_name"), "Google Compute Engine") || s.dmi("sys_vendor") == "Google"
}

// saveLocked writes the inventory file. A failure is logged, not returned:
// the inventory in memory still serves this process.
func (s *System) saveLocked(inv *Inventory) {
	if s.StateDir == "" {
		return
	}
	b, err := json.MarshalIndent(inv, "", "  ")
	if err == nil {
		err = s.writeState(InventoryFile, append(b, '\n'))
	}
	if err != nil {
		s.log().Warn("could not save the inventory; preflight and actions will not see the registered serials", "err", err)
	}
}

// writeState replaces a file in the state directory atomically.
func (s *System) writeState(name string, b []byte) error {
	if s.StateDir == "" {
		return errors.New("nvidia: no state directory")
	}
	if err := os.MkdirAll(s.StateDir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.StateDir, name+".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(s.StateDir, name))
}
