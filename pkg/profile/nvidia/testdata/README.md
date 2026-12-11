# Fixtures for pkg/profile/nvidia

Two sets. `gke-a3-highgpu-1g/` is **captured from a real node**. The files
next to this README are **synthesized**: written in the format the tool is
documented to produce, for the cases no real node has shown yet (8 GPUs, a
lost GPU, Xid lines, running processes).

## Captured: `gke-a3-highgpu-1g/`

One H100 on a GKE Spot `a3-highgpu-1g`, Container-Optimized OS, kernel
6.12.110+, GKE-managed open kernel module driver 580.178.04, captured
2026-12-11 with the node idle and healthy. nvidia-smi was run chrooted into
the host root, as the profile runs it. Every query exited 0 with nothing on
stderr. `gke_capture_test.go` runs the parsers and the preflight suite over
these files.

| File | Command |
| --- | --- |
| `inventory.csv`, `health.csv`, `remapped_rows.csv`, `driver.csv` | the queries in the table below |
| `version.txt` | `nvidia-smi --version` |
| `table.txt` | plain `nvidia-smi` |
| `kmsg_boot.txt` | `/dev/kmsg` from boot: the first record, two with `KEY=value` continuation lines, and every record from the driver loading to the end of the log |

What the capture settled:

- The synthesized formats were right: no parser needed a change. Unknown-value
  and flag spellings match for the values an idle healthy GPU prints (`No`,
  `Not Active`, `Enabled`, `Disabled`, `Default`); the bracketed error values
  (`[N/A]`, `[GPU is lost]`) are still unconfirmed.
- The board serial is readable on a GCE VM (`1654423012175`).
- Driver 580 still accepts the `clocks_throttle_reasons.*` field names.
- Persistence mode is `Disabled`: GKE does not run nvidia-persistenced. The
  driver check's default expectation (`Enabled`) fails there, so the GKE
  values set `NODE_HEALTH_NVIDIA_PERSISTENCE_MODE=any`.
- `--query-compute-apps` prints nothing at all on an idle node (exit 0).
- The driver's load line is `NVRM: loading NVIDIA UNIX Open Kernel Module`,
  at priority 3. The open driver logs no `NVRM: GPU at PCI:...` or `GPU Board
  Serial Number` line at load, and one NVRM record carries the continuation
  flag (`4,568,93759701,c;NVRM: nvCheckFailedNoLog: ...`). The clean boot has
  no Xid line, so the Xid text itself is still unconfirmed.
- The GCE metadata server a Workload Identity pod sees answers `instance/id`
  and `instance/zone` and returns 404 for `instance/attributes/physical_host`.
  This VM has no physical host in the Compute API either (no placement
  policy), so the machine's identity is its GPU serial alone.

## Synthesized

Replace each with a capture when a node can produce it. If a capture differs
in shape, fix the parser and keep the capture as the fixture.

| File | Stands for | Capture with |
| --- | --- | --- |
| `inventory_8.csv` | 8 healthy GPUs | `nvidia-smi --query-gpu=index,uuid,serial,pci.bus_id,name --format=csv,noheader` |
| `inventory_1.csv` | the 1-GPU integration node | same |
| `inventory_lost.csv` | GPU at 3B fell off the bus: 7 rows, renumbered, and an error line | same, after an Xid 79 (also note the exit code, and whether the error line is on stdout or stderr) |
| `health_8.csv` | per-GPU health | `nvidia-smi --query-gpu=index,uuid,pci.bus_id,temperature.gpu,ecc.errors.corrected.volatile.total,ecc.errors.corrected.aggregate.total,ecc.errors.uncorrected.volatile.total,ecc.errors.uncorrected.aggregate.total,clocks_throttle_reasons.hw_slowdown,clocks_throttle_reasons.hw_thermal_slowdown,clocks_throttle_reasons.hw_power_brake_slowdown --format=csv,noheader,nounits` |
| `remapped_rows_8.csv` | row remap state | `nvidia-smi --query-remapped-rows=gpu_uuid,gpu_bus_id,remapped_rows.correctable,remapped_rows.uncorrectable,remapped_rows.pending,remapped_rows.failure --format=csv,noheader` |
| `driver_8.csv` | driver and modes | `nvidia-smi --query-gpu=index,uuid,driver_version,vbios_version,persistence_mode,compute_mode,ecc.mode.current --format=csv,noheader` |
| `compute_apps.csv` | processes on the GPUs | `nvidia-smi --query-compute-apps=gpu_uuid,pid,process_name --format=csv,noheader` while a job runs |
| `version.txt` | CUDA version, newer drivers | `nvidia-smi --version` |
| `table_header.txt` | CUDA version, any driver | first lines of plain `nvidia-smi` |
| `kmsg_records.txt` | `/dev/kmsg` records with Xid lines | `cat /dev/kmsg` on the node (one record per read; continuation lines start with a space) |

Things the synthesized files assume and a capture must confirm (see above for
what the 1-GPU capture already has):

- Unknown values are printed in square brackets (`[N/A]`, `[Not Supported]`,
  `[Unknown Error]`, `[GPU is lost]`).
- Flags print as `Yes`/`No` (remapped rows), `Active`/`Not Active` (clock
  throttle reasons) and `Enabled`/`Disabled` (modes).
- The driver still accepts the `clocks_throttle_reasons.*` field names (newer
  drivers also call them `clocks_event_reasons.*`). A field the driver rejects
  is dropped from the query at run time, so a rename loses that column, not
  the detector; the rejection message the code looks for is
  `Field "<name>" is not a valid field to query`.
- The serial is readable on a GCE VM. Where it is `[N/A]` the GPU UUID is
  registered in its place.
- The Xid line in a kmsg record is exactly the `NVRM: Xid (PCI:...)` text the
  shared fixtures in `pkg/profile/xid/testdata` use.

GPU UUIDs, serials and PCI addresses in the synthesized files are made up.
