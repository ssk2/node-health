# node-component-preflight

The component preflight suite of node-health: targeted stressors for one node's components (CPU, memory, storage and NVIDIA GPUs) in one small binary. It runs the checks it is asked for, one after another, and prints **one JSON document on stdout**. Logs go to stderr.

It is written in Rust because it is the part that stresses hardware; everything else in the repository is Go. The Go adapter in [`pkg/preflight/component`](../pkg/preflight/component) runs this binary and turns its document into `profile.CheckResult` values, so a failed result becomes a `preflight:<failure>` event like any other preflight failure. See "Preflight and scheduling" in [docs/DESIGN.md](../docs/DESIGN.md).

## Build and test

Rust does not need to be installed. From the repository root:

```
make rs-test          # cargo fmt --check, cargo clippy -D warnings, cargo test, in the rust Docker image
make rs-build         # static musl binary at preflight-rs/target/release/node-component-preflight (Linux)
make rs-build-gpu     # glibc binary at preflight-rs/target/gnu/release/, the one that can run the GPU checks
make image            # the node-health image, with the static binary at /usr/local/bin/
make component-image  # the component-preflight image for GPU nodes, with the glibc binary
make rs-ptx           # regenerate kernels/stress.ptx from kernels/stress.cu (nvcc, in the CUDA toolkit image)
make rs-test-known-answers  # recompute the GPU known answers on the CPU (minutes)
```

With a local toolchain, `cargo test` in this directory does the same. The tests need Linux for CPU pinning and the page-cache drop to do anything; elsewhere both report "not done" and the rest still runs. No test needs a GPU: the GPU stressors are tested against a fake backend that runs the kernels' arithmetic on the CPU (`src/gpu/fake.rs`).

### Two builds of one crate

The same source builds twice, and the only difference is the C library:

| Build | Where | Host checks | GPU checks |
| --- | --- | --- | --- |
| static, musl (`make rs-build`) | the node-health image (distroless/static) | run | `unavailable`: a static binary has no dynamic loader, so it cannot load the NVIDIA driver |
| dynamic, glibc (`make rs-build-gpu`) | the `component-preflight` image (distroless/cc, 10 MB) | run | run, when the container has the driver and a GPU |

There is no cargo feature and no CUDA toolkit anywhere at run time. The GPU code is always compiled in; it loads the driver's own `libcuda.so.1` (the CUDA driver API) and `libnvidia-ml.so.1` (NVML) with `dlopen`, looking in the loader's path and then in `/usr/local/nvidia/lib64` (where GKE mounts the driver), `/usr/lib/x86_64-linux-gnu`, `/usr/lib64` and `/run/nvidia/driver/usr/lib/x86_64-linux-gnu`. The kernels are PTX text embedded in the binary (`kernels/stress.ptx`, generated from `kernels/stress.cu`) and compiled by the driver when it starts. The image holds nothing from NVIDIA: a pod gets the libraries from the node by asking for `nvidia.com/gpu`.

## Checks

| Name | State | What it does |
| --- | --- | --- |
| `cpu_compute` | built | Same integer and floating-point workload on every core; digests must agree and match a known answer; per-core throughput |
| `memory_pattern` | built | Walking ones, address-in-address and seeded random patterns, each followed by its inverse, written and verified across threads |
| `storage_scratch` | built | Seeded random file in a scratch directory: write, fsync, read back, compare |
| `gpu_hbm_bandwidth` | built, run on an H100 | Fills 90% of each GPU's memory with the `memory_pattern` patterns, verifies on the GPU, times a device-to-device copy |
| `gpu_tensor_core` | built, run on an H100 | The design's `matmul_checksum`: the same integer, f64 and f32 matmul on every GPU; digests must agree and match a known answer; per-GPU throughput |
| `gpu_power_thermal_soak` | built, run on an H100 | Every GPU at full load for the soak time while NVML is sampled for temperature, power and throttle reasons; every cycle's digest checked |
| `gpu_nvlink_bandwidth` | built, tested on the fake backend only | Verified peer-to-peer copies between every ordered pair of GPUs; needs 2 GPUs |
| `gpu_dcgm_diag` | built, tested on fixtures only | Runs `dcgmi diag -r 2 -j` and maps its results per GPU; needs dcgmi and a DCGM host engine |

A check that cannot run where it is asked for has status `unavailable` with a message that says why, and no results; the adapter turns that into a check error (run result ERROR), never a pass. That is every GPU check in the static build or with no NVIDIA driver or GPU, `gpu_nvlink_bandwidth` with fewer than 2 GPUs, `gpu_power_thermal_soak` without NVML, and `gpu_dcgm_diag` without dcgmi or without a host engine to talk to.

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

### The GPU checks in general

Every GPU the driver lists is tested, each on its own thread and in its own CUDA context, all starting together. A device is `gpu<N>` where N is the NVML index, which is what `nvidia-smi` and node-monitor use (the CUDA ordinal can differ; the two are matched by UUID, and each result carries `name` and `uuid` in its details). In a pod that is the GPUs the pod was given.

- **`gpu_device_error`** on `gpu<N>`, in any GPU check: the GPU returned an error while it was being opened or stressed (a context that cannot be created, an allocation refused, a kernel that fails with an uncorrectable ECC error or a GPU that has fallen off the bus). The driver's error is in `error`. A GPU that errors under load has failed the check; the other GPUs are still judged.
- Before any check, the kernels are compiled once. If the driver cannot do that (it is too old for the PTX, or its PTX compiler `libnvidia-ptxjitcompiler.so.1` is not in the container), that is a fact about the installation and every GPU check is `unavailable`, not a failure of every GPU.
- "Slow against its peers" uses the upper median: with two GPUs the faster one is the yardstick. A node with one GPU has no peers, and only the absolute limits (`--gpu-memory-min-gbps`, `--gpu-min-rate`, `--gpu-nvlink-min-gbps`) apply; they are off unless set, and are meant to come from the profile's fleet baseline.

### gpu_hbm_bandwidth

Allocates `--gpu-memory-fraction` (default 0.9) of each GPU's free memory in one buffer, a little less if the driver refuses. Six passes as in `memory_pattern`: walking ones, address-in-address and random-from-seed, each followed by its inverse. A pass is a fill kernel and then a verify kernel, both on the GPU in launches of 1 GiB, so nothing crosses PCIe but a count and the first few words that differ. Then the first half of the buffer is copied over the second half device-to-device (`cuMemcpyDtoD`), timed, and the second half is verified against the first.

- **`gpu_memory_miscompare`**: a word read back differently. The details give the count and up to 16 miscompares with the phase (`pattern` or `copy`), pattern, byte offset in the test buffer, expected and actual words, their XOR and the number of differing bits.
- **`gpu_memory_bandwidth_low`**: bandwidth below `--gpu-memory-min-gbps`, when that is set.
- One result per GPU. The value is the memory traffic during the copy in `GB/s`: every byte copied is read once and written once, so it is twice `copy_gbps` (bytes copied per second). `write_gbps` and `read_gbps` are the fill and verify kernels' rates over the six passes. 1 GB = 10^9 bytes.
- Limits: the offset is in the test buffer, not a physical address, so the result cannot name a memory module or page; the driver's row-remap and ECC counters (the Go profile's `row_remap_ecc` check) are what say where. Memory that other processes hold is not tested.

### gpu_tensor_core

This is the design's `matmul_checksum`. A *round* multiplies two n x n matrices (default 1024) three times over on the GPU: in wrapping 64-bit integers, in `f64` and in `f32`, one thread per element of the product. Every input word comes from the seed. A *cycle* is `--gpu-rounds` rounds (default 64), each with its own seed, folded into one 64-bit digest. The check runs `--gpu-cycles` cycles (default 8) after one unmeasured warm-up round.

The floating-point part is bit-reproducible, and the known answer covers it. The float inputs are the top 53 (24) bits of the integer inputs scaled to [-0.5, 0.5), which is exact; each dot product is one rounded multiply and one rounded add per term, in index order, in a single thread; the kernels are compiled with `--fmad=false`, so the multiply and add are never fused (a unit test checks the PTX has no `fma`). IEEE 754 fixes all of those results, so a correct GPU and a correct CPU get the same bits. The known answers in `src/gpu/workload.rs` are computed on a CPU by the Rust reference of the kernel (`--gpu-digest`), and a real H100 produced the same digests (`6fca042183ac2ea9` for the default cycle, `1ca32cf8db0fc149` for the soak's).

- **Reference.** The known answer, which exists for the default seed with 1024 x 64, 4096 x 4 and 64 x 4. Otherwise what most GPUs computed in their first cycle; with one GPU, that GPU's own first cycle (so only a fault that comes and goes is caught).
- **`gpu_digest_mismatch`** on `gpu<N>`: a cycle's digest differs from the reference. This is silent data corruption. The details list the cycles and the XOR.
- **`gpu_known_answer_mismatch`** on `*`: two or more GPUs agree in every cycle on a digest that is not the known answer (a fault common to the node, or a stale table). A lone GPU that differs from the known answer gets `gpu_digest_mismatch`.
- **`gpu_digest_disagreement`** on `*`: no known answer and no majority.
- **`gpu_compute_slow`** on `gpu<N>`: throughput below `--gpu-slow-fraction` (default 0.5) of its peers' median, or below `--gpu-min-rate`.
- Results: one for the node (`*`, the median throughput) and one per GPU, in `rounds/s`. A round is `3 n^3` multiply-adds (`multiply_adds_per_round` in the node result).
- What it is not: the name is the design's, but this does not drive the tensor cores as such. Those are reached only through cuBLAS or cuDNN (FP8, BF16 GEMM), which would mean shipping the CUDA libraries. The kernel exercises the integer and floating-point datapaths of every SM, the caches and the memory, which is what a silent-corruption check needs; it is not a measure of GEMM throughput in TFLOPS.

### gpu_power_thermal_soak

Holds every GPU at full load together and samples NVML twice a second for temperature, power draw, utilisation and the reasons the GPU gives for throttling its clocks. The load is the same matmul in larger matrices (`--gpu-soak-matrix-size`, default 4096, `--gpu-soak-rounds`, default 4): they do not fit in the GPU's cache, so the memory works as hard as the cores. On an H100 that draws about 665 W of the 700 W limit; the 1024 matrices of `gpu_tensor_core` draw about 440 W. Every cycle's digest is checked as in `gpu_tensor_core`, against the known answer, so a GPU that starts to corrupt data once it is hot is caught too.

The load is held for `--gpu-soak-time`, by default (and at most) the time budget less a tenth, so that the check completes within its budget.

- **`gpu_digest_mismatch`** on `gpu<N>` (and `gpu_known_answer_mismatch`, `gpu_digest_disagreement` on `*`): as in `gpu_tensor_core`.
- **`gpu_thermal_throttle`**: NVML reported a software or hardware thermal slowdown in any sample.
- **`gpu_power_throttle`**: NVML reported a hardware power-brake slowdown.
- **`gpu_clock_throttle`**: NVML reported a hardware slowdown with neither of those reasons.
- **`gpu_over_temperature`**: the temperature reached `--gpu-max-temp`, or the GPU's own slowdown temperature when the flag is not given (89 C on the H100 tested).
- **`gpu_power_low`**: the mean power over the second half of the soak is below `--gpu-slow-fraction` of its peers' median, under the same load. Needs 2 GPUs.
- **`gpu_throughput_drop`**: throughput in the last quarter of the soak is below `--gpu-slow-fraction` of the first quarter's.
- **`gpu_compute_slow`**: throughput over the whole soak below `--gpu-slow-fraction` of its peers' median.
- The software power cap (`sw_power_cap`) is recorded in `throttle_reasons` and does not fail: it is a GPU working at its power limit.
- Results: one per GPU, whose value is the peak temperature in `C` with the limit as threshold, and details `temperature_start_c` (at rest, before the load), `power_avg_w`, `power_max_w`, `power_limit_w`, `utilization_avg_pct`, `throttle_reasons`, `rounds_per_s` and the first and last quarter's rates; and one for the node (`*`), whose value is the GPUs' power under load added up, in `W`.
- When more than one fault is found the result is named after the first of the list above; the details show the rest.

### gpu_nvlink_bandwidth

For every ordered pair of GPUs, one pair at a time: fills a buffer (`--gpu-nvlink-bytes`, default 1 GiB) on the sending GPU with a random pattern of its own, copies it to the receiving GPU four times with `cuMemcpyPeer` (the first copy is not timed), and verifies it there with the verify kernel.

- **`gpu_p2p_miscompare`** on `gpu<N>-gpu<M>` (from N to M): what arrived differs from what was sent, with the count and up to 16 miscompares.
- **`gpu_p2p_bandwidth_low`**: the pair is below `--gpu-slow-fraction` of the pairs' median, or below `--gpu-nvlink-min-gbps`.
- **`gpu_device_error`**: a GPU of the pair could not be opened, or the copy failed.
- One result per ordered pair, in `GB/s`, with `peer_access` (whether the driver says the two GPUs can address each other directly) in the details.
- With fewer than 2 GPUs the check is `unavailable`.
- **Not verified on hardware.** The test node has one GPU, so this check has only run against the fake backend. Two things in particular are untested: that `cuMemcpyPeer` between two contexts takes the NVLink path without `cuCtxEnablePeerAccess`, and what bandwidth to expect. It also does not read the NVLink error counters (CRC, replay, recovery) before and after, which the design asks for; that is NVML's `nvmlDeviceGetNvLinkErrorCounter` and is not built.

### gpu_dcgm_diag

Runs `dcgmi diag -r <level> -j` (`--dcgm-level`, default 2; `--dcgmi` and `--dcgm-host` say which dcgmi and which host engine) and maps the JSON: one result per GPU DCGM reported on and one for the node (`*`, the tests that are not about a GPU). dcgmi is stopped when the time budget runs out or the run is cancelled.

- **`gpu_dcgm_diag_failed`**: a test's status for that GPU is `Fail`. The value is the number of failed tests; `failed` lists them with DCGM's messages, `warned` the tests with status `Warn` (which do not fail), and `tests` every test's status.
- `unavailable` when dcgmi is not found or says it cannot reach a host engine; `error` when it prints nothing usable.
- The parser reads both the DCGM 3 shape (`"gpu_id": "0"`) and the DCGM 4 shape (`"entity_group": "GPU", "entity_id": 0`).
- **Not verified against a real dcgmi.** Neither image holds DCGM, and the fixtures in `testdata/dcgm/` were written from DCGM's documented output, not captured. Level 2 takes about two minutes on a real node, so it needs `--time-budget` raised from the default.

### Measured on a real H100

One Spot `a3-highgpu-1g` on GKE (1 x H100 80GB HBM3, driver 580.178.04, CUDA driver API 13.0, 26 vCPU), the `component-preflight` image run as an unprivileged pod asking for `nvidia.com/gpu: 1`. The documents are in `testdata/h100/`.

| Check | What ran | Measured |
| --- | --- | --- |
| `gpu_hbm_bandwidth` | 76.0 GB of the 84.5 GB free (85.0 GB total), 6 passes and the copy, in 0.55 s | 0 miscompares; fill 3197 GB/s, verify 2889 GB/s, copy 1486 GB/s (value 2972 GB/s of traffic) |
| `gpu_tensor_core` | 8 cycles of 64 rounds at 1024 x 1024, in 2.5 s | every cycle `6fca042183ac2ea9`, the CPU's known answer; 219.9 rounds/s |
| `gpu_power_thermal_soak` | 100 s at 4096 x 4096, 89 cycles, 202 NVML samples | every cycle `1ca32cf8db0fc149`, the CPU's known answer; 662 W mean and 668 W peak of a 700 W limit; 54 C at the start, 66 C peak against an 89 C slowdown temperature; 100% utilisation; no throttle reasons; 3.56 rounds/s in the first quarter, 3.64 in the last |
| `gpu_nvlink_bandwidth` | nothing: `unavailable`, the node has 1 GPU | |
| `gpu_dcgm_diag` | nothing: `unavailable`, no dcgmi in the image | |

These rates are just under the H100's published memory bandwidth (about 3.35 TB/s for HBM3), which is what a kernel limited by memory should show. They are timings of whole launches over 76 GB, each ended with a context synchronise, and have not been compared with another tool.

With faults injected on the same GPU: a flipped bit 9 in `gpu_hbm_bandwidth` was reported as `gpu_memory_miscompare`, 1 miscompare at offset 38008347032 with XOR `0000000000000200`; a flipped bit in `gpu_tensor_core` as `gpu_digest_mismatch` in cycle 7 only; `slow` in `gpu_tensor_core` with `--gpu-min-rate 100` as `gpu_compute_slow` (43.3 rounds/s); `slow` in the soak as `gpu_throughput_drop` (3.56 rounds/s falling to 0.78); a flipped bit in the soak as `gpu_digest_mismatch` in cycle 0. Not provoked on hardware, and so tested on the fake backend only: the throttle, over-temperature, low-power and peer-comparison failures, `gpu_device_error`, and everything that needs a second GPU.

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
--gpu-memory-fraction F share of each GPU's free memory to test (default 0.9)
--gpu-memory-min-gbps F fail a GPU below this copy bandwidth (default off)
--gpu-matrix-size N     gpu_tensor_core: n of the n x n matrices (default 1024)
--gpu-rounds N          gpu_tensor_core: rounds per cycle (default 64)
--gpu-cycles N          gpu_tensor_core: cycles (default 8)
--gpu-slow-fraction F   slow, low-power and throughput-drop limit against peers (default 0.5)
--gpu-min-rate F        gpu_tensor_core: fail below this many rounds/s (default off)
--gpu-soak-time DUR     how long the soak holds its load (default: the time budget less a tenth)
--gpu-soak-matrix-size N, --gpu-soak-rounds N   the soak's load (default 4096, 4)
--gpu-max-temp C        soak temperature limit (default: the GPU's slowdown temperature)
--gpu-nvlink-bytes SIZE bytes per peer-to-peer copy (default 1G)
--gpu-nvlink-min-gbps F fail a pair below this bandwidth (default off)
--dcgm-level N          dcgmi diag -r level, 1 to 4 (default 2)
--dcgm-host HOST        DCGM host engine, as dcgmi --host takes it
--dcgmi PATH            the dcgmi to run (default: dcgmi on PATH)
--pretty                indent the JSON
--cpu-digest            print the digest for --seed and --cpu-iterations, and exit
--gpu-digest            print the GPU cycle digest for --seed, --gpu-matrix-size and --gpu-rounds,
                        computed on the CPU, and exit
--version, --help
```

A default run (the host checks) takes about 3 seconds on a 12-CPU machine: roughly 1 to 2 seconds for `cpu_compute` whatever the core count, and under half a second each for memory and storage at the default sizes. The defaults are small so that a run is safe anywhere; a real fleet should pass sizes that match the machine. `--checks gpu` on one H100 takes about 3 seconds for `gpu_tensor_core`, under a second for `gpu_hbm_bandwidth`, and the soak time for the soak.

**Time budget and cancellation.** Every stressor checks its budget and the cancel flag between blocks of work (at most a few milliseconds apart on the host; between kernel launches on a GPU, which is a few milliseconds for the memory kernels and up to about 0.3 seconds for a soak round on an H100). When the budget runs out the check stops with status `timed_out`. SIGTERM or SIGINT stops the current check, marks it and the remaining ones `cancelled`, and the document is still printed; a second signal ends the process at once.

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
| `checks[].status` | string | `completed` (results say pass or fail), `unavailable` (a check that cannot run here: no GPU or driver, the static build, one GPU for a pair check, no dcgmi), `timed_out`, `cancelled`, `error` (could not run) |
| `checks[].message` | string | Why the status is not `completed`; empty exactly when it is |
| `checks[].duration_ms` | integer | Wall time of the check |
| `results` | array | One entry per device checked. A `completed` check has at least one. A `timed_out` check has only failed results, for faults found before the budget ran out. Other statuses have none |
| `results[].check` | string | A name in `checks` |
| `results[].device` | string | `*` for the node, `cpu<N>` (the kernel's CPU number), `gpu<N>` (the NVML index), `gpu<N>-gpu<M>` (a copy from N to M). Unique per check |
| `results[].passed` | boolean | |
| `results[].failure` | string | Present exactly when `passed` is false. Lower-case letters, digits and underscores, at most 54 bytes: it becomes the event signature `preflight:<failure>` |
| `results[].value` | number | Optional. The measurement |
| `results[].threshold` | number | Optional. What `value` is judged against, when there is a limit |
| `results[].unit` | string | Unit of `value` and `threshold`; may be empty |
| `results[].details` | object | Free-form, per check |
| `results[].injected` | boolean | True when a fault was injected into this device's result |

Failure names in this version: `cpu_digest_mismatch`, `cpu_known_answer_mismatch`, `cpu_digest_disagreement`, `cpu_core_slow`, `memory_miscompare`, `memory_bandwidth_low`, `storage_miscompare`, `storage_io_error`, `storage_throughput_low`, `gpu_device_error`, `gpu_memory_miscompare`, `gpu_memory_bandwidth_low`, `gpu_digest_mismatch`, `gpu_known_answer_mismatch`, `gpu_digest_disagreement`, `gpu_compute_slow`, `gpu_thermal_throttle`, `gpu_power_throttle`, `gpu_clock_throttle`, `gpu_over_temperature`, `gpu_power_low`, `gpu_throughput_drop`, `gpu_p2p_miscompare`, `gpu_p2p_bandwidth_low`, `gpu_dcgm_diag_failed`.

The GPU checks were added without a new schema version: no field changed, and the checks were already named in version 1 (as `unavailable`). What is new is failure names, keys under `details`, and the `gpu<N>-gpu<M>` device form.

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
| `gpu_hbm_bandwidth:gpu<N>[:bitflip[:<bit>]]` | Flips one bit of the middle word of that GPU's buffer, in GPU memory, after the first fill |
| `gpu_tensor_core:gpu<N>[:bitflip[:<bit>]]` | The kernel XORs one bit into one element of one matmul of that GPU's last cycle |
| `gpu_tensor_core:gpu<N>:slow` | Makes that GPU's worker about five times slower (seen as slow against peers, or against `--gpu-min-rate`) |
| `gpu_power_thermal_soak:gpu<N>[:bitflip[:<bit>]]` | The same corruption in that GPU's first soak cycle |
| `gpu_power_thermal_soak:gpu<N>:slow` | Makes that GPU about five times slower from halfway through the soak (seen as `gpu_throughput_drop`) |
| `gpu_nvlink_bandwidth:gpu<N>[:bitflip[:<bit>]]` | Flips one bit of what arrives at that GPU from every other GPU |

It cannot happen by accident: it needs **both** the `--inject-fault` flag, which `--help` does not list, **and** the environment variable set to `1`. The flag without the variable is a usage error (exit 2); the variable without the flag does nothing. A spec naming a check that is not selected, or a CPU or GPU that is not under test, is also a usage error; nothing can be injected into `gpu_dcgm_diag`. Every injection is logged on stderr as `WARNING: FAULT INJECTION ACTIVE`, sets `injected` and `injections` at the top of the document, and sets `injected` on each affected result. The Go adapter copies that into the result's details.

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
src/sys.rs       unsafe: sched_setaffinity and posix_fadvise
src/gpu/mod.rs       the Backend and Device traits the GPU stressors are written against
src/gpu/hbm.rs       gpu_hbm_bandwidth       src/gpu/tensor.rs   gpu_tensor_core
src/gpu/soak.rs      gpu_power_thermal_soak  src/gpu/nvlink.rs   gpu_nvlink_bandwidth
src/gpu/dcgm.rs      gpu_dcgm_diag
src/gpu/workload.rs  the CPU reference of the matmul kernel, and the known answers
src/gpu/cuda.rs      unsafe: the traits on libcuda.so.1 and libnvidia-ml.so.1, loaded with dlopen
src/gpu/fake.rs      the traits on the CPU, with injectable faults, for the unit tests
kernels/stress.cu    the four kernels (fill, verify, matgen, matmul)
kernels/stress.ptx   their PTX, generated by `make rs-ptx` and embedded in the binary
testdata/h100/       documents captured from a real H100
testdata/dcgm/       dcgmi diag JSON written from DCGM's documented output
tests/cli.rs         runs the built binary
```

`unsafe` is denied crate-wide and allowed in two modules only: `src/sys.rs` (two system calls) and `src/gpu/cuda.rs` (the foreign functions of the driver).

Dependencies: `serde` and `serde_json` for the document, `libc` for the system calls and `dlopen`, `signal-hook` for SIGTERM and SIGINT. Nothing was added for the GPU checks.
