# Test data

## h100/: real captures

The JSON documents `node-component-preflight` printed on a real GPU, unedited. One Spot `a3-highgpu-1g` node on GKE (1 x NVIDIA H100 80GB HBM3, driver 580.178.04, CUDA driver API 13.0, 26 vCPU, Container-Optimized OS), the `component-preflight` image run as an unprivileged pod with `nvidia.com/gpu: 1`, on 2026-12-10.

| File | Command |
| --- | --- |
| `all-checks-clean.json` | `--checks all --time-budget 120s --gpu-soak-time 100s` |
| `gpu-injected-bitflip-and-soak-slow.json` | `--checks gpu_hbm_bandwidth,gpu_tensor_core,gpu_power_thermal_soak --time-budget 40s --inject-fault gpu_hbm_bandwidth:gpu0:bitflip:9 --inject-fault gpu_tensor_core:gpu0:bitflip:5 --inject-fault gpu_power_thermal_soak:gpu0:slow` |
| `gpu-injected-slow-and-soak-bitflip.json` | `--checks gpu_tensor_core,gpu_power_thermal_soak --time-budget 20s --gpu-min-rate 100 --inject-fault gpu_tensor_core:gpu0:slow --inject-fault gpu_power_thermal_soak:gpu0:bitflip:40` |

The failures in the last two are injected (`"injected": true`); the GPU itself showed no fault. `gpu_nvlink_bandwidth` and `gpu_dcgm_diag` are `unavailable` in the first because the node has one GPU and no dcgmi: there is no real capture of either.

## dcgm/: not captures

`dcgmi diag -j` output written by hand from DCGM's documented JSON shapes (DCGM 3 with `gpu_id`, DCGM 4 with `entity_group` and `entity_id`), for the parser's tests. They have not been compared with a real dcgmi.
