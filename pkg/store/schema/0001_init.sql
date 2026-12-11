CREATE TABLE Machines (
  machine_id        STRING(36) NOT NULL,   -- UUIDv4
  accelerator_profile STRING(64) NOT NULL, -- e.g. nvidia-h100-sxm-8
  host_serial       STRING(128),
  csp               STRING(16),            -- gcp, aws, mock
  csp_instance_id   STRING(128),
  csp_physical_host STRING(256),           -- GCE resourceStatus.physicalHost
  zone              STRING(64),
  topology_group_id STRING(64),
  identity_key      STRING(MAX) NOT NULL,  -- store.IdentityKey of the hardware; what "same machine" means
  node_name         STRING(253),           -- last node this hardware ran as; current mapping is NodeAttachments
  state             STRING(16) NOT NULL,
  state_version     INT64 NOT NULL,        -- optimistic concurrency for the FSM
  state_since       TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp = true),  -- commit time of the latest transition
  first_seen        TIMESTAMP NOT NULL,
  last_heartbeat    TIMESTAMP,
  updated_at        TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (machine_id);

CREATE UNIQUE INDEX MachinesByIdentity ON Machines(identity_key);  -- one row per piece of hardware, checked in the registering transaction
CREATE INDEX MachinesByState ON Machines(accelerator_profile, state) STORING (node_name, state_since);
CREATE NULL_FILTERED INDEX MachinesByInstance ON Machines(csp, csp_instance_id);  -- lookup; an instance outlives its hardware
CREATE NULL_FILTERED INDEX MachinesBySerial ON Machines(host_serial);  -- lookup; not unique across retired epochs

-- Which machine is on each node right now. Machines is the history of the
-- hardware; this is the only place a node or instance maps to one machine.
CREATE TABLE NodeAttachments (
  node_name       STRING(253) NOT NULL,
  node_uid        STRING(36) NOT NULL,   -- Kubernetes Node UID; changes when the Node object is recreated
  machine_id      STRING(36) NOT NULL,
  csp             STRING(16),
  csp_instance_id STRING(128),
  attached_at     TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (node_name);

CREATE UNIQUE INDEX AttachmentsByMachine ON NodeAttachments(machine_id);
CREATE UNIQUE NULL_FILTERED INDEX AttachmentsByInstance ON NodeAttachments(csp, csp_instance_id);

CREATE TABLE Devices (
  machine_id   STRING(36) NOT NULL,
  device_id    STRING(32) NOT NULL,  -- gpu0..gpu7, nic0..nic7, nvswitch0..
  kind         STRING(16) NOT NULL,  -- GPU, NIC, NVSWITCH, CPU, DIMM
  serial       STRING(128),
  uuid         STRING(64),           -- GPU-xxxxxxxx
  pci_bus_id   STRING(32),
  model        STRING(64),
  firmware     STRING(64),           -- VBIOS / NIC FW
  first_seen   TIMESTAMP NOT NULL,
  last_seen    TIMESTAMP NOT NULL,
) PRIMARY KEY (machine_id, device_id),
  INTERLEAVE IN PARENT Machines ON DELETE CASCADE;

CREATE INDEX DevicesBySerial ON Devices(kind, serial);  -- follow a part across hosts

CREATE TABLE HealthEvents (
  machine_id     STRING(36) NOT NULL,
  event_time     TIMESTAMP NOT NULL,
  event_id       STRING(36) NOT NULL,
  source         STRING(32) NOT NULL,  -- node-monitor, preflight, controller
  signature      STRING(64) NOT NULL,  -- xid:79, nvlink:crc_rate, host:mce_uncorrected
  severity       STRING(8)  NOT NULL,  -- HARD, SOFT, INFO
  device_id      STRING(32),
  xid            INT64,
  burst_count    INT64 NOT NULL DEFAULT (1),
  message        STRING(MAX),
  attributes     JSON,                 -- raw fields, counters, pid, etc.
  node_name      STRING(253),
  workloads      JSON,                 -- pods/jobs on the node at event time
  driver_version STRING(32),
  ingested_at    TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (machine_id, event_time DESC, event_id),
  INTERLEAVE IN PARENT Machines ON DELETE CASCADE,
  ROW DELETION POLICY (OLDER_THAN(event_time, INTERVAL 400 DAY));

CREATE INDEX EventsBySignature ON HealthEvents(signature, event_time DESC) STORING (severity, device_id);
-- Ingest order, for the controller's tail poll. The key only ever grows, so
-- writes land on the index's last split: fine at a few thousand nodes, and
-- the place to add a shard prefix (or switch to the change stream) beyond.
CREATE INDEX EventsByIngest ON HealthEvents(ingested_at, machine_id, event_id);

CREATE TABLE StateTransitions (
  machine_id        STRING(36) NOT NULL,
  transition_time   TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp = true),
  from_state        STRING(16) NOT NULL,
  to_state          STRING(16) NOT NULL,
  rule_name         STRING(128),
  policy_version    STRING(64),
  trigger_event_id  STRING(36),
  actor             STRING(128) NOT NULL,  -- controller or user email
  reason            STRING(MAX),
) PRIMARY KEY (machine_id, transition_time DESC),
  INTERLEAVE IN PARENT Machines ON DELETE CASCADE;

CREATE TABLE RepairActions (
  machine_id     STRING(36) NOT NULL,
  action_id      STRING(36) NOT NULL,
  signature      STRING(64) NOT NULL,  -- what the ladder is counting against
  rule_name      STRING(128) NOT NULL,
  rung           INT64 NOT NULL,
  action         STRING(64) NOT NULL,  -- reboot, gpu_reset, csp_report, ...
  status         STRING(16) NOT NULL,  -- PENDING, RUNNING, SUCCEEDED, FAILED, TIMED_OUT
  created_at     TIMESTAMP NOT NULL,
  finished_at    TIMESTAMP,
  soak_passed_at TIMESTAMP,            -- null until clean for the soak period
  evidence_uri   STRING(MAX),
  error          STRING(MAX),
  policy_version STRING(64) NOT NULL,
) PRIMARY KEY (machine_id, action_id),
  INTERLEAVE IN PARENT Machines ON DELETE CASCADE;

CREATE TABLE PreflightRuns (
  machine_id    STRING(36) NOT NULL,
  run_id        STRING(36) NOT NULL,
  trigger       STRING(16) NOT NULL,  -- NEW, POST_REPAIR, PERIODIC, MANUAL
  suite_version STRING(64) NOT NULL,
  started_at    TIMESTAMP NOT NULL,
  finished_at   TIMESTAMP,
  result        STRING(16),           -- PASS, FAIL, ERROR
) PRIMARY KEY (machine_id, run_id),
  INTERLEAVE IN PARENT Machines ON DELETE CASCADE;

CREATE TABLE PreflightResults (
  machine_id STRING(36) NOT NULL,
  run_id     STRING(36) NOT NULL,
  check_name STRING(64) NOT NULL,     -- dcgm_diag_r2, nccl_allreduce, matmul_checksum
  device_id  STRING(32) NOT NULL,     -- '*' for node-level checks
  passed     BOOL NOT NULL,
  value      FLOAT64,
  threshold  FLOAT64,
  unit       STRING(16),
  details    JSON,
) PRIMARY KEY (machine_id, run_id, check_name, device_id),
  INTERLEAVE IN PARENT PreflightRuns ON DELETE CASCADE;

CREATE TABLE CspCases (
  case_id       STRING(36) NOT NULL,
  machine_id    STRING(36) NOT NULL,
  csp           STRING(16) NOT NULL,
  csp_case_ref  STRING(128),          -- operation or ticket ID from the CSP
  fault_reason  STRING(32) NOT NULL,  -- PERFORMANCE, SILENT_DATA_CORRUPTION, UNRECOVERABLE_GPU_ERROR, CHIP_ERROR
  status        STRING(16) NOT NULL,  -- OPEN, ACKNOWLEDGED, IN_REPAIR, RESOLVED, REJECTED
  opened_at     TIMESTAMP NOT NULL,
  updated_at    TIMESTAMP NOT NULL,
  resolved_at   TIMESTAMP,
  resolution    STRING(MAX),
  evidence_uri  STRING(MAX),
) PRIMARY KEY (case_id);

CREATE INDEX CasesByMachine ON CspCases(machine_id, opened_at DESC);
CREATE INDEX OpenCases ON CspCases(status, opened_at);

-- One row per controller deployment: how far it has read the event stream,
-- when it last ran, and whether the fleet brake is on. The dashboard reads it.
CREATE TABLE ControllerState (
  controller_id      STRING(64) NOT NULL,   -- one per cluster, e.g. the cluster name
  cursor_ingested_at TIMESTAMP,             -- position in HealthEvents ingest order
  cursor_machine_id  STRING(36),
  cursor_event_id    STRING(36),
  leader             STRING(253),           -- pod name of the current leader
  last_heartbeat     TIMESTAMP NOT NULL,
  brake_tripped_at   TIMESTAMP,             -- null while the fleet brake is off
  brake_reason       STRING(MAX),
  updated_at         TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (controller_id);

CREATE CHANGE STREAM HealthStream FOR HealthEvents, PreflightRuns, CspCases;
