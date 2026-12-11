# Fixtures for pkg/profile/nvidia

**Every file here is synthesized.** None was captured from a real GPU node:
the profile was built before one existed. Each is written in the format the
tool is documented to produce, and must be replaced with a real capture from
the first H100 node (GKE, `a3-highgpu-1g`, GKE-managed driver). If a capture
differs in shape, fix the parser and keep the capture as the fixture.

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

Things the synthesized files assume and a capture must confirm:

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

GPU UUIDs, serials and PCI addresses are made up.
