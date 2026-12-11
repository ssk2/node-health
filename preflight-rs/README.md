# node-component-preflight

The component preflight suite of node-health: targeted stressors for one node's components, in one small static binary. It runs the checks it is asked for, one after another, and prints **one JSON document on stdout**. Logs go to stderr.

It is written in Rust because it is the part that stresses hardware; everything else in the repository is Go. The Go adapter in [`pkg/preflight/component`](../pkg/preflight/component) runs this binary and turns its document into `profile.CheckResult` values, so a failed result becomes a `preflight:<failure>` event like any other preflight failure. See "Preflight and scheduling" in [docs/DESIGN.md](../docs/DESIGN.md).

## Build and test

Rust does not need to be installed. From the repository root:

```
make rs-test    # cargo fmt --check, cargo clippy -D warnings, cargo test, in the rust Docker image
make rs-build   # static musl binary at preflight-rs/target/release/node-component-preflight (Linux)
make image      # the node-health image, with the binary at /usr/local/bin/
```

With a local toolchain, `cargo test` in this directory does the same. The tests need Linux for CPU pinning and the page-cache drop to do anything; elsewhere both report "not done" and the rest still runs.

## Checks

| Name | State | What it does |
| --- | --- | --- |
| `cpu_compute` | built | Same integer and floating-point workload on every core; digests must agree and match a known answer; per-core throughput |
| `memory_pattern` | built | Walking ones, address-in-address and seeded random patterns, each followed by its inverse, written and verified across threads |
| `storage_scratch` | built | Seeded random file in a scratch directory: write, fsync, read back, compare |
| `gpu_hbm_bandwidth` | recognised, unavailable | Needs CUDA |
| `gpu_tensor_core` | recognised, unavailable | Needs CUDA |
| `gpu_nvlink_bandwidth` | recognised, unavailable | Needs CUDA |
| `gpu_power_thermal_soak` | recognised, unavailable | Needs CUDA and NVML |
| `gpu_dcgm_diag` | recognised, unavailable | Needs dcgmi and the DCGM host engine |

### cpu_compute

One worker per allowed CPU (the process's cpuset), pinned to it with `sched_setaffinity`, all started together. Each runs `--cpu-iterations` steps. A step multiplies two random 32x32 matrices in wrapping 64-bit integers and in `f64`, takes a division and a square root of every element, folds every result bit into a running 64-bit digest, and runs a 2048-round multiply-rotate hash chain. Each step's inputs depend on the digest so far, so one wrong bit changes everything after it. Only `+`, `*`, `/` and `sqrt` are used on floats, which IEEE 754 defines exactly, so the digest is the same on every correct CPU (checked here on arm64 natively and x86-64 under emulation).

- **Reference.** The known answer embedded in `src/cpu.rs`, which exists for the default seed with 20000 or 64 iterations. Any other seed or length has no known answer; the reference is then the digest most cores share.
- **`cpu_digest_mismatch`** on `cpu<N>`: that core's digest differs from the reference. This is silent data corruption.
- **`cpu_known_answer_mismatch`** on `*`: every core agrees on a digest that is not the known answer (a fault common to the node, or a stale table).
- **`cpu_digest_disagreement`** on `*`: no known answer and no majority, so nothing says which core is right.
- **`cpu_core_slow`** on `cpu<N>`: a pinned core's throughput is below `--cpu-slow-fraction` (default 0.5) of the median. Not judged when pinning failed, because an unpinned worker's rate says nothing about a core.
- Results: one for the node (`*`, value is the median throughput) and one per core (value is its throughput, threshold is the slow limit), in `iterations/s`.
- To regenerate the known answers after changing the workload: `node-component-preflight --cpu-digest --seed 1 --cpu-iterations 20000` (and `64`).

### memory_pattern

Allocates `--memory-bytes` and makes six passes: each of walking ones (one set bit per word, moving with the address), address-in-address (each word holds its own byte offset) and random-from-seed, then its bitwise inverse, so every bit of every word holds both values. Each pass is a write of the whole buffer followed by a verify, both split across `--threads` threads.

- **`memory_miscompare`**: a word read back differently. The details give the count and, for the first 16, the pattern, the byte offset in the buffer, expected and actual words, their XOR and the number of differing bits.
- **`memory_bandwidth_low`**: bandwidth below `--memory-min-gbps`, when that is set.
- One result for the node; the value is bandwidth in `GB/s` (bytes written plus bytes verified over the time taken; 1 GB = 10^9 bytes), with `write_gbps` and `read_gbps` in the details.
- Limits: the offset is in the test buffer, not a physical address, so the result cannot name a DIMM (that needs `/proc/self/pagemap` with `CAP_SYS_ADMIN`, and EDAC for the DIMM map). Memory is not locked, and the test covers only what it allocates: size it to the pod's memory limit.

### storage_scratch

Creates a file in `--scratch-dir` (which must exist), unlinks it at once, writes `--storage-bytes` of seeded random data in 1 MiB blocks, calls fsync, asks the kernel to drop the file's cached pages (`posix_fadvise(DONTNEED)`), then reads it back and compares every byte.

- **`storage_miscompare`**: bytes read back differently, or a short read. The details give the count, the first 16 offsets with expected and actual bytes, and both checksums.
- **`storage_io_error`**: the kernel returned `EIO`. Any other I/O error (no space, read-only, permissions) means the check could not run and gives status `error`.
- **`storage_throughput_low`**: write throughput, fsync included, below `--storage-min-mbps`, when that is set.
- One result for the node; the value is write throughput in `MB/s` (10^6 bytes), with `read_mbps` and `page_cache_dropped` in the details.
- Cleanup: the file has no name from the moment it is open, so nothing is left behind even after SIGKILL. Where early unlink is not possible the file is removed when the check returns.
- Limits: the page-cache drop is advisory, and does nothing on tmpfs, so the read-back may be served from memory; `read_mbps` far above the device's speed says so. It is buffered I/O, not `O_DIRECT`.

### GPU stressors (not in this build)

These are the stressors the design's component-suite paragraph names. They need CUDA and a GPU, which the build and test environment for this crate does not have, so they are not faked: asking for one gives status `unavailable` with a message, no results, and the adapter turns that into a check error (run result ERROR). The intended implementations, each reporting one result per `gpu<N>` (or per link) and judged against the **fleet baseline stored per profile**, not a fixed number:

| Check | What it would run | Measures | Pass criterion |
| --- | --- | --- | --- |
| `gpu_hbm_bandwidth` | A CUDA kernel that fills nearly all of each GPU's memory with the same patterns as `memory_pattern` and verifies them on the device, then timed large `memcpy`-style device-to-device copies within the GPU | Miscompares; HBM bandwidth in GB/s | Zero miscompares; bandwidth within X% of the baseline for the GPU model |
| `gpu_tensor_core` | Fixed-size GEMM loops through cuBLAS/cuBLASLt in BF16 and FP8, inputs from the seed, result checksummed on the device | Checksum per GPU; throughput in TFLOPS per precision | Checksum equal to the reference for that GPU model and library version (and equal across the node's GPUs); throughput within X% of baseline |
| `gpu_nvlink_bandwidth` | `cudaMemcpyPeer` of a large buffer between every ordered GPU pair, one pair at a time, with NVML link counters read before and after | Bandwidth in GB/s per pair; CRC, replay and recovery counter deltas per link | Bandwidth within X% of baseline per pair; counter deltas zero |
| `gpu_power_thermal_soak` | All GPUs at full load (the tensor-core loop) for the soak time while NVML is sampled each second | Peak temperature, power draw, clock-throttle reasons, throughput at the end against the start | No HW-slowdown, thermal or power-brake throttle reasons; temperature under the profile's limit; throughput drop within X% |
| `gpu_dcgm_diag` | `dcgmi diag -r 3` (or 4) with JSON output, parsed per test and per GPU | Each DCGM test's result | All tests pass. This one wraps a tool and could as well live in the Go NVIDIA profile; it is listed so the name is reserved |

The first four would be a `cuda` cargo feature linking the CUDA runtime, built in a separate image stage from an NVIDIA base image, with the same JSON schema (devices `gpu<N>` and `gpu<N>-gpu<M>`).

## Usage

```
node-component-preflight [flags]

--checks LIST           comma-separated names or groups: host (default), gpu, all
--list-checks           print every check name and exit
--time-budget DUR       limit for EACH check: 500ms, 30s, 2m, 1h (default 60s)
--threads N             worker threads; 0 = one per allowed CPU (default 0)
--seed N                seed for every pattern and workload (default 1)
--cpu-iterations N      cpu_compute workload length per core (default 20000)
--cpu-slow-fraction F   slow-core limit as a fraction of the median (default 0.5)
--memory-bytes SIZE     memory to test: 4096, 512M, 8G (default 256M)
--memory-min-gbps F     fail below this bandwidth (default off)
--scratch-dir DIR       directory on the disk to test (default: system temp dir)
--storage-bytes SIZE    scratch file size (default 64M)
--storage-min-mbps F    fail below this write throughput (default off)
--pretty                indent the JSON
--cpu-digest            print the digest for --seed and --cpu-iterations, and exit
--version, --help
```

A default run takes about 3 seconds on a 12-CPU machine: roughly 1 to 2 seconds for `cpu_compute` whatever the core count, and under half a second each for memory and storage at the default sizes. The defaults are small so that a run is safe anywhere; a real fleet should pass sizes that match the machine.

**Time budget and cancellation.** Every stressor checks its budget and the cancel flag between blocks of work (at most a few milliseconds apart). When the budget runs out the check stops with status `timed_out`. SIGTERM or SIGINT stops the current check, marks it and the remaining ones `cancelled`, and the document is still printed; a second signal ends the process at once.

**Exit status.** `0`: the run finished and the document says what was found, whether pass or fail, including checks that are `unavailable`, `timed_out` or `error`. `1`: internal error, no valid document. `2`: bad usage. `3`: interrupted; the document marks what was cancelled.

## JSON schema (version 1)

One object on one line (or indented with `--pretty`). Unknown fields are never emitted; a consumer should reject a `schema_version` it does not know.

```json
{
  "schema_version": 1,
  "tool": "node-component-preflight",
  "tool_version": "0.1.0",
  "seed": 1,
  "injected": false,
  "injections": [],
  "checks": [
    {"name": "cpu_compute", "status": "completed", "message": "", "duration_ms": 2251},
    {"name": "gpu_hbm_bandwidth", "status": "unavailable", "message": "gpu_hbm_bandwidth is not available in this build: ...", "duration_ms": 0}
  ],
  "results": [
    {"check": "cpu_compute", "device": "*", "passed": true, "value": 9984.9, "unit": "iterations/s", "details": {"cores": 12, "known_answer": "matched"}, "injected": false},
    {"check": "cpu_compute", "device": "cpu3", "passed": false, "failure": "cpu_digest_mismatch", "value": 11538.5, "threshold": 4992.4, "unit": "iterations/s", "details": {"digest": "…", "expected_digest": "…", "xor": "…"}, "injected": false}
  ]
}
```

| Field | Type | Meaning |
| --- | --- | --- |
| `schema_version` | integer | `1`. Changes whenever a field changes meaning, is added or is removed |
| `tool`, `tool_version` | string | `node-component-preflight` and the crate version |
| `seed` | integer | The `--seed` used |
| `injected` | boolean | True when any fault was injected. Such a run says nothing about the hardware |
| `injections` | array of string | The fault specs in force, in canonical form; empty exactly when `injected` is false |
| `checks` | array | One entry per requested check, in the order run |
| `checks[].name` | string | Check name |
| `checks[].status` | string | `completed` (results say pass or fail), `unavailable` (a recognised check this build cannot run), `timed_out`, `cancelled`, `error` (could not run) |
| `checks[].message` | string | Why the status is not `completed`; empty exactly when it is |
| `checks[].duration_ms` | integer | Wall time of the check |
| `results` | array | One entry per device checked. A `completed` check has at least one. A `timed_out` check has only failed results, for faults found before the budget ran out. Other statuses have none |
| `results[].check` | string | A name in `checks` |
| `results[].device` | string | `*` for the node, `cpu<N>` (the kernel's CPU number), `gpu<N>`. Unique per check |
| `results[].passed` | boolean | |
| `results[].failure` | string | Present exactly when `passed` is false. Lower-case letters, digits and underscores, at most 54 bytes: it becomes the event signature `preflight:<failure>` |
| `results[].value` | number | Optional. The measurement |
| `results[].threshold` | number | Optional. What `value` is judged against, when there is a limit |
| `results[].unit` | string | Unit of `value` and `threshold`; may be empty |
| `results[].details` | object | Free-form, per check |
| `results[].injected` | boolean | True when a fault was injected into this device's result |

Failure names in this version: `cpu_digest_mismatch`, `cpu_known_answer_mismatch`, `cpu_digest_disagreement`, `cpu_core_slow`, `memory_miscompare`, `memory_bandwidth_low`, `storage_miscompare`, `storage_io_error`, `storage_throughput_low`.

The binary validates the document against these rules before printing it and exits `1` instead of printing one that breaks them.

## Fault injection (tests and the k3d demo only)

The failure path can be exercised without broken hardware. A fault corrupts what the real stressor sees, so detection and reporting run end to end:

```
NODE_COMPONENT_PREFLIGHT_ALLOW_FAULT_INJECTION=1 \
  node-component-preflight --inject-fault cpu_compute:cpu3 --inject-fault 'memory_pattern:*:bitflip:9'
```

| Spec | Effect |
| --- | --- |
| `cpu_compute:cpu<N>[:bitflip[:<bit>]]` | Flips one bit of that core's running digest halfway through |
| `cpu_compute:cpu<N>:slow` | Makes that core run about five times slower |
| `memory_pattern:*[:bitflip[:<bit>]]` | Flips one bit of the middle word after the first write pass |
| `storage_scratch:*[:bitflip[:<bit>]]` | Flips one bit of the middle byte of the file after fsync |

It cannot happen by accident: it needs **both** the `--inject-fault` flag, which `--help` does not list, **and** the environment variable set to `1`. The flag without the variable is a usage error (exit 2); the variable without the flag does nothing. A spec naming a check that is not selected, or a CPU that is not under test, is also a usage error. Every injection is logged on stderr as `WARNING: FAULT INJECTION ACTIVE`, sets `injected` and `injections` at the top of the document, and sets `injected` on each affected result. The Go adapter copies that into the result's details.

## Code layout

```
src/main.rs      arguments, signals, print the document, exit status
src/cli.rs       flags
src/run.rs       runs the selected checks in order
src/schema.rs    the JSON document and its validation
src/checks.rs    check and failure names
src/cpu.rs       cpu_compute        src/memory.rs   memory_pattern
src/storage.rs   storage_scratch    src/fault.rs    fault injection
src/budget.rs    time budget and cancellation
src/prng.rs      SplitMix64, stream hash, checksum
src/sys.rs       the only unsafe code: sched_setaffinity and posix_fadvise
tests/cli.rs     runs the built binary
```

Dependencies: `serde` and `serde_json` for the document, `libc` for the two system calls, `signal-hook` for SIGTERM and SIGINT.
