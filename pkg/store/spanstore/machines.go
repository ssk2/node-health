package spanstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/google/uuid"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/store"
)

// Machines, NodeAttachments and Devices: what hardware exists and which node
// it is on.

const (
	tableMachines    = "Machines"
	tableAttachments = "NodeAttachments"
	tableDevices     = "Devices"
)

var (
	// machineCols is what scanMachine reads. identity_key is not in it: it is
	// written at registration and only ever used to look a machine up.
	machineCols = []string{
		"machine_id", "accelerator_profile", "host_serial", "csp", "csp_instance_id", "csp_physical_host",
		"zone", "topology_group_id", "node_name", "state", "state_version", "state_since", "first_seen",
		"last_heartbeat", "updated_at",
	}
	attachmentCols = []string{"node_name", "node_uid", "machine_id", "csp", "csp_instance_id", "attached_at"}
	deviceCols     = []string{
		"machine_id", "device_id", "kind", "serial", "uuid", "pci_bus_id", "model", "firmware", "first_seen", "last_seen",
	}
)

var (
	sqlMachineByIdentity = `SELECT ` + columns(machineCols, "") + `
		FROM Machines@{FORCE_INDEX=MachinesByIdentity}
		WHERE identity_key = @key`

	sqlMachineByNode = `SELECT ` + columns(machineCols, "m") + `
		FROM NodeAttachments a
		JOIN Machines m ON m.machine_id = a.machine_id
		WHERE a.node_name = @node`

	// A machine is displaced when the node it last ran as is now attached to
	// another machine. A detached machine has no node_name and never joins.
	sqlDisplacedMachines = `SELECT ` + columns(machineCols, "m") + `
		FROM Machines m
		JOIN NodeAttachments a ON a.node_name = m.node_name
		WHERE m.state != @retired AND a.machine_id != m.machine_id
		ORDER BY m.machine_id`

	sqlListMachines = `SELECT ` + columns(machineCols, "") + ` FROM Machines`

	sqlAttachmentNodesOfMachine = `SELECT node_name
		FROM NodeAttachments@{FORCE_INDEX=AttachmentsByMachine}
		WHERE machine_id = @machine`

	sqlListDevices = `SELECT ` + columns(deviceCols, "") + `
		FROM Devices WHERE machine_id = @machine ORDER BY device_id`

	sqlDeviceFirstSeen = `SELECT device_id, first_seen FROM Devices WHERE machine_id = @machine`
)

func scanMachine(row *spanner.Row) (store.Machine, error) {
	var (
		m                                              store.Machine
		hostSerial, csp, instance, physHost, zone, top spanner.NullString
		node                                           spanner.NullString
		state                                          string
		heartbeat                                      spanner.NullTime
	)
	err := row.Columns(&m.ID, &m.AcceleratorProfile, &hostSerial, &csp, &instance, &physHost, &zone, &top,
		&node, &state, &m.StateVersion, &m.StateSince, &m.FirstSeen, &heartbeat, &m.UpdatedAt)
	if err != nil {
		return store.Machine{}, err
	}
	m.HostSerial, m.CSP, m.CSPInstanceID, m.CSPPhysicalHost = hostSerial.StringVal, csp.StringVal, instance.StringVal, physHost.StringVal
	m.Zone, m.TopologyGroupID, m.NodeName = zone.StringVal, top.StringVal, node.StringVal
	m.State = fsm.State(state)
	m.StateSince, m.FirstSeen, m.UpdatedAt = m.StateSince.UTC(), m.FirstSeen.UTC(), m.UpdatedAt.UTC()
	m.LastHeartbeat = timeOf(heartbeat)
	return m, nil
}

func scanAttachment(row *spanner.Row) (store.Attachment, error) {
	var (
		a             store.Attachment
		csp, instance spanner.NullString
	)
	if err := row.Columns(&a.NodeName, &a.NodeUID, &a.MachineID, &csp, &instance, &a.AttachedAt); err != nil {
		return store.Attachment{}, err
	}
	a.CSP, a.CSPInstanceID, a.AttachedAt = csp.StringVal, instance.StringVal, a.AttachedAt.UTC()
	return a, nil
}

func scanDevice(row *spanner.Row) (store.Device, error) {
	var (
		d                                  store.Device
		kind                               string
		serial, uuid, pci, model, firmware spanner.NullString
	)
	err := row.Columns(&d.MachineID, &d.DeviceID, &kind, &serial, &uuid, &pci, &model, &firmware, &d.FirstSeen, &d.LastSeen)
	if err != nil {
		return store.Device{}, err
	}
	d.Kind = events.DeviceKind(kind)
	d.Serial, d.UUID, d.PCIBusID, d.Model, d.Firmware = serial.StringVal, uuid.StringVal, pci.StringVal, model.StringVal, firmware.StringVal
	d.FirstSeen, d.LastSeen = d.FirstSeen.UTC(), d.LastSeen.UTC()
	return d, nil
}

// readMachine reads one Machines row by key.
func readMachine(ctx context.Context, q querier, machineID string) (store.Machine, error) {
	row, err := q.ReadRow(ctx, tableMachines, spanner.Key{machineID}, machineCols)
	if err != nil {
		return store.Machine{}, wrap(err, fmt.Sprintf("machine %q", machineID))
	}
	return scanMachine(row)
}

// readAttachment reads one NodeAttachments row by key.
func readAttachment(ctx context.Context, q querier, nodeName string) (store.Attachment, error) {
	row, err := q.ReadRow(ctx, tableAttachments, spanner.Key{nodeName}, attachmentCols)
	if err != nil {
		return store.Attachment{}, wrap(err, fmt.Sprintf("attachment for node %q", nodeName))
	}
	return scanAttachment(row)
}

// machinesExist fails with store.ErrNotFound if any of the machines is
// missing. Inside a transaction it also keeps them from being deleted
// underneath the write.
func machinesExist(ctx context.Context, q querier, ids ...string) error {
	want := map[string]bool{}
	var keys []spanner.KeySet
	for _, id := range ids {
		if !want[id] {
			want[id] = true
			keys = append(keys, spanner.Key{id})
		}
	}
	err := q.Read(ctx, tableMachines, spanner.KeySets(keys...), []string{"machine_id"}).Do(func(row *spanner.Row) error {
		var id string
		if err := row.Columns(&id); err != nil {
			return err
		}
		delete(want, id)
		return nil
	})
	if err != nil {
		return err
	}
	for id := range want {
		return notFound("machine", id)
	}
	return nil
}

// --- Reader ---

func (s *Store) GetMachine(ctx context.Context, machineID string) (store.Machine, error) {
	return readMachine(ctx, s.client.Single(), machineID)
}

func (s *Store) GetMachineByNode(ctx context.Context, nodeName string) (store.Machine, error) {
	ms, err := query(ctx, s.client.Single(), sqlMachineByNode, map[string]any{"node": nodeName}, scanMachine)
	if err != nil {
		return store.Machine{}, err
	}
	if len(ms) == 0 {
		return store.Machine{}, notFound("attachment for node", nodeName)
	}
	return ms[0], nil
}

func (s *Store) GetAttachment(ctx context.Context, nodeName string) (store.Attachment, error) {
	return readAttachment(ctx, s.client.Single(), nodeName)
}

func (s *Store) ListDisplacedMachines(ctx context.Context) ([]store.Machine, error) {
	return query(ctx, s.client.Single(), sqlDisplacedMachines, map[string]any{"retired": string(fsm.Retired)}, scanMachine)
}

func (s *Store) ListMachines(ctx context.Context, f store.MachineFilter) ([]store.Machine, error) {
	var where []string
	params := map[string]any{}
	if f.Profile != "" {
		where = append(where, "accelerator_profile = @profile")
		params["profile"] = f.Profile
	}
	if f.Zone != "" {
		where = append(where, "zone = @zone")
		params["zone"] = f.Zone
	}
	if len(f.States) > 0 {
		where = append(where, "state IN UNNEST(@states)")
		params["states"] = strs(f.States)
	}
	sql := sqlListMachines
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	return query(ctx, s.client.Single(), sql+" ORDER BY machine_id", params, scanMachine)
}

func (s *Store) ListDevices(ctx context.Context, machineID string) ([]store.Device, error) {
	return query(ctx, s.client.Single(), sqlListDevices, map[string]any{"machine": machineID}, scanDevice)
}

// --- NodeWriter ---

// RegisterMachine implements store.NodeWriter. It is one read-write
// transaction. Two nodes registering the same new hardware at once both look
// the identity up under a lock, so one of them is retried and finds the row
// the other inserted; the unique index MachinesByIdentity is the backstop.
func (s *Store) RegisterMachine(ctx context.Context, r store.Registration) (store.Machine, error) {
	if err := r.Validate(); err != nil {
		return store.Machine{}, err
	}
	key, err := store.IdentityKey(r)
	if err != nil {
		return store.Machine{}, err
	}

	var m store.Machine
	commit, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		// 1. Resolve the hardware identity to a machine, inserting it if new.
		found, err := query(ctx, txn, sqlMachineByIdentity, map[string]any{"key": key}, scanMachine)
		if err != nil {
			return err
		}
		known := len(found) > 0
		if known {
			m = found[0]
		} else {
			m = store.Machine{ID: uuid.NewString(), State: fsm.Initial, StateVersion: 1, FirstSeen: r.SeenAt.UTC()}
		}
		m.AcceleratorProfile = r.AcceleratorProfile
		m.HostSerial = r.HostSerial
		m.CSP = r.CSP
		m.CSPInstanceID = r.CSPInstanceID
		m.CSPPhysicalHost = r.CSPPhysicalHost
		m.Zone = r.Zone
		m.TopologyGroupID = r.TopologyGroupID
		m.NodeName = r.NodeName

		// What a registration may write to Machines. It never touches state,
		// state_version or state_since of an existing row.
		cols := []string{
			"machine_id", "accelerator_profile", "host_serial", "csp", "csp_instance_id", "csp_physical_host",
			"zone", "topology_group_id", "node_name", "updated_at",
		}
		vals := []any{
			m.ID, m.AcceleratorProfile, nullString(m.HostSerial), nullString(m.CSP), nullString(m.CSPInstanceID),
			nullString(m.CSPPhysicalHost), nullString(m.Zone), nullString(m.TopologyGroupID), nullString(m.NodeName),
			spanner.CommitTimestamp,
		}
		var muts []*spanner.Mutation
		if known {
			muts = append(muts, spanner.Update(tableMachines, cols, vals))
		} else {
			cols = append(cols, "identity_key", "state", "state_version", "state_since", "first_seen")
			vals = append(vals, key, string(m.State), m.StateVersion, spanner.CommitTimestamp, m.FirstSeen)
			muts = append(muts, spanner.Insert(tableMachines, cols, vals))
		}

		// 2. Record the inventory, keeping first_seen of devices already known.
		firstSeen := map[string]time.Time{}
		if known {
			err := txn.Query(ctx, spanner.Statement{SQL: sqlDeviceFirstSeen, Params: map[string]any{"machine": m.ID}}).Do(func(row *spanner.Row) error {
				var id string
				var t time.Time
				if err := row.Columns(&id, &t); err != nil {
					return err
				}
				firstSeen[id] = t
				return nil
			})
			if err != nil {
				return err
			}
		}
		for _, d := range r.Devices {
			first, ok := firstSeen[d.DeviceID]
			if !ok {
				first = r.SeenAt
			}
			muts = append(muts, spanner.InsertOrUpdate(tableDevices, deviceCols, []any{
				m.ID, d.DeviceID, string(d.Kind), nullString(d.Serial), nullString(d.UUID), nullString(d.PCIBusID),
				nullString(d.Model), nullString(d.Firmware), first, r.SeenAt,
			}))
		}

		// 3. Point the node's attachment at this machine. A machine has at
		// most one attachment (AttachmentsByMachine is unique), so drop the
		// one it had under another node name. Any machine previously attached
		// to this node is displaced: its row is not touched here, and the
		// controller retires it.
		if known {
			nodes, err := query(ctx, txn, sqlAttachmentNodesOfMachine, map[string]any{"machine": m.ID}, func(row *spanner.Row) (string, error) {
				var node string
				return node, row.Columns(&node)
			})
			if err != nil {
				return err
			}
			for _, node := range nodes {
				if node != r.NodeName {
					muts = append(muts, spanner.Delete(tableAttachments, spanner.Key{node}))
				}
			}
		}
		muts = append(muts, spanner.InsertOrUpdate(tableAttachments, attachmentCols, []any{
			r.NodeName, r.NodeUID, m.ID, nullString(r.CSP), nullString(r.CSPInstanceID), spanner.CommitTimestamp,
		}))
		return txn.BufferWrite(muts)
	})
	if err != nil {
		return store.Machine{}, wrap(err, fmt.Sprintf("registering node %q", r.NodeName))
	}
	m.UpdatedAt = commit.UTC()
	if m.StateSince.IsZero() { // a new machine
		m.StateSince = commit.UTC()
	}
	return m, nil
}

func (s *Store) Heartbeat(ctx context.Context, machineID string, at time.Time) error {
	_, err := s.client.Apply(ctx, []*spanner.Mutation{
		spanner.Update(tableMachines, []string{"machine_id", "last_heartbeat", "updated_at"},
			[]any{machineID, nullTime(at), spanner.CommitTimestamp}),
	})
	return wrap(err, fmt.Sprintf("machine %q", machineID))
}

// --- ControllerWriter ---

// DetachNode implements store.ControllerWriter: a compare-and-clear on the
// attachment's machine and Node UID, in one transaction.
func (s *Store) DetachNode(ctx context.Context, machineID, nodeUID string) error {
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		m, err := readMachine(ctx, txn, machineID)
		if err != nil {
			return err
		}
		notAttached := fmt.Errorf("spanstore: machine %s is not attached under node UID %q: %w", machineID, nodeUID, store.ErrNotAttached)
		if m.NodeName == "" || nodeUID == "" {
			return notAttached
		}
		a, err := readAttachment(ctx, txn, m.NodeName)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (a.MachineID != machineID || a.NodeUID != nodeUID)) {
			// The attachment is gone, belongs to another machine, or was
			// renewed under a new Node since the caller looked.
			return notAttached
		}
		if err != nil {
			return err
		}
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.Delete(tableAttachments, spanner.Key{m.NodeName}),
			spanner.Update(tableMachines, []string{"machine_id", "node_name", "updated_at"},
				[]any{machineID, spanner.NullString{}, spanner.CommitTimestamp}),
		})
	})
	return wrap(err, fmt.Sprintf("detaching machine %q", machineID))
}
