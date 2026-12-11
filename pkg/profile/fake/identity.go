package fake

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/profile/xid"
	"github.com/ssk2/node-health/pkg/store"
)

// CSP is the cloud provider a fake node registers under. It makes the
// hardware identity the GPU serial set plus the physical host, as on a real
// cloud VM (store.IdentityKey).
const CSP = "mock"

// Identity is the synthetic hardware identity of a fake node. It is random,
// never derived from the node name: a node name can survive a recreate, the
// hardware under it does not.
type Identity struct {
	HostSerial string    `json:"host_serial"`
	GPUs       []GPU     `json:"gpus"`
	CreatedAt  time.Time `json:"created_at"`
}

// GPU is one synthetic GPU.
type GPU struct {
	Index    int    `json:"index"`
	Serial   string `json:"serial"`
	UUID     string `json:"uuid"`       // GPU-xxxxxxxx-...
	PCIBusID string `json:"pci_bus_id"` // 0000:3b:00.0
}

// The PCI slots of the 8 GPUs. The layout is a property of the board, so it
// is the same on every fake host; serials and UUIDs are what differ.
var pciSlots = [GPUCount]string{
	"0000:0f:00.0", "0000:18:00.0", "0000:3b:00.0", "0000:5e:00.0",
	"0000:86:00.0", "0000:af:00.0", "0000:c1:00.0", "0000:d8:00.0",
}

// GPUByPCI returns the index of the GPU at a PCI address. It accepts the
// short form the driver logs in Xid lines (0000:3b:00).
func (id Identity) GPUByPCI(pciBusID string) (int, bool) {
	for _, g := range id.GPUs {
		if xid.SamePCIDevice(g.PCIBusID, pciBusID) {
			return g.Index, true
		}
	}
	return 0, false
}

func (id Identity) validate() error {
	if id.HostSerial == "" {
		return errors.New("no host serial")
	}
	if len(id.GPUs) != GPUCount {
		return fmt.Errorf("%d GPUs, want %d", len(id.GPUs), GPUCount)
	}
	for i, g := range id.GPUs {
		if g.Index != i || g.Serial == "" || g.UUID == "" || g.PCIBusID == "" {
			return fmt.Errorf("GPU entry %d is incomplete", i)
		}
	}
	return nil
}

// Identity reads the identity file. The error wraps os.ErrNotExist if the
// node has none yet.
func (n *Node) Identity() (Identity, error) {
	var id Identity
	if err := n.readJSON(IdentityFile, &id); err != nil {
		return Identity{}, err
	}
	if err := id.validate(); err != nil {
		return Identity{}, fmt.Errorf("fake: %s: %w", n.path(IdentityFile), err)
	}
	return id, nil
}

// EnsureIdentity returns the node's identity, writing a new random one if
// the file is missing. A file that exists but cannot be read is an error and
// is left alone: silently replacing it would retire the machine.
func (n *Node) EnsureIdentity() (Identity, error) {
	var id Identity
	err := n.locked(func() (err error) {
		id, err = n.ensureIdentityLocked()
		return err
	})
	return id, err
}

func (n *Node) ensureIdentityLocked() (Identity, error) {
	id, err := n.Identity()
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	id, err = randomIdentity(n.now())
	if err != nil {
		return Identity{}, err
	}
	if err := n.writeJSON(IdentityFile, id); err != nil {
		return Identity{}, err
	}
	return id, nil
}

// DeleteIdentity removes the identity file. The next EnsureIdentity, by a
// restarted or still running node-monitor, writes a new one: this is how a
// host replacement is simulated.
func (n *Node) DeleteIdentity() error {
	return n.locked(func() error {
		if err := os.Remove(n.path(IdentityFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("fake: %w", err)
		}
		return nil
	})
}

// NewIdentity simulates a host replacement in one step: it replaces the
// identity with a new random one and wipes the injected faults, since those
// belonged to the old hardware. The kernel log is left as it is: the
// detector has already read it, and truncating it under a running detector
// could hide the next lines written.
func (n *Node) NewIdentity() (Identity, error) {
	var id Identity
	err := n.locked(func() (err error) {
		if id, err = randomIdentity(n.now()); err != nil {
			return err
		}
		if err := n.writeJSON(IdentityFile, id); err != nil {
			return err
		}
		if err := n.writeJSON(StateFile, newState()); err != nil {
			return err
		}
		return nil
	})
	return id, err
}

// Inventory returns what node-monitor registers for this node: the host
// serial, the mock CSP fields and the 8 GPUs, from the identity file (which
// it writes on first use). node-monitor fills in the profile, the node UID
// and the time. The instance ID is the node name; the physical host and the
// topology group are the fake host serial, since on 8x H100 the failure
// domain is the host.
func (n *Node) Inventory(_ context.Context, nodeName string) (store.Registration, error) {
	id, err := n.EnsureIdentity()
	if err != nil {
		return store.Registration{}, err
	}
	r := store.Registration{
		AcceleratorProfile: Name,
		HostSerial:         id.HostSerial,
		CSP:                CSP,
		CSPInstanceID:      nodeName,
		CSPPhysicalHost:    id.HostSerial,
		TopologyGroupID:    id.HostSerial,
		NodeName:           nodeName,
	}
	for _, g := range id.GPUs {
		r.Devices = append(r.Devices, store.Device{
			DeviceID: DeviceID(g.Index),
			Kind:     events.DeviceGPU,
			Serial:   g.Serial,
			UUID:     g.UUID,
			PCIBusID: g.PCIBusID,
			Model:    gpuModel,
			Firmware: gpuFirmware,
		})
	}
	return r, nil
}

const (
	gpuModel    = "Fake H100"
	gpuFirmware = "96.00.fa.ke"
)

func randomIdentity(now time.Time) (Identity, error) {
	host, err := randomHex(6)
	if err != nil {
		return Identity{}, err
	}
	id := Identity{HostSerial: "FAKEHOST-" + strings.ToUpper(host), CreatedAt: now.UTC()}
	for i := 0; i < GPUCount; i++ {
		serial, err := randomDigits(13)
		if err != nil {
			return Identity{}, err
		}
		uuid, err := randomUUID()
		if err != nil {
			return Identity{}, err
		}
		id.GPUs = append(id.GPUs, GPU{Index: i, Serial: serial, UUID: "GPU-" + uuid, PCIBusID: pciSlots[i]})
	}
	return id, nil
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("fake: %w", err)
	}
	return fmt.Sprintf("%x", b), nil
}

// randomDigits returns an n-digit decimal string, like an NVIDIA board
// serial number.
func randomDigits(n int) (string, error) {
	max := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n-1)), nil)
	v, err := rand.Int(rand.Reader, new(big.Int).Mul(max, big.NewInt(9)))
	if err != nil {
		return "", fmt.Errorf("fake: %w", err)
	}
	return v.Add(v, max).String(), nil // first digit is never 0
}

func randomUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("fake: %w", err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
