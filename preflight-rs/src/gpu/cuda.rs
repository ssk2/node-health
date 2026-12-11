//! The NVIDIA driver backend, and the only unsafe code of the GPU stressors.
//!
//! Nothing here is linked at build time. The CUDA driver API (libcuda.so.1)
//! and NVML (libnvidia-ml.so.1) are part of the driver installation, which
//! the container runtime or the GKE device plugin mounts into a GPU
//! container; they are loaded with dlopen, and the kernels are the PTX text
//! in kernels/stress.ptx, compiled by the driver when a device is opened. So
//! the binary needs no CUDA toolkit, and runs (reporting the GPU checks
//! unavailable) on a machine with no GPU at all.
//!
//! dlopen needs a dynamically linked binary. The static musl build has no
//! dynamic loader, so `open` fails there with a message that says so.
//!
//! Safety, in general: every foreign function is called with pointers to
//! live locals or to buffers whose length is passed alongside, the signatures
//! below are those of cuda.h and nvml.h for the 64-bit Linux ABI, and device
//! memory is only ever addressed through a `Buf` this module allocated, with
//! the range checked against its size first.

use std::ffi::{c_char, c_int, c_uint, c_void, CStr, CString};
use std::ptr;
use std::sync::Arc;

use super::{Backend, Buf, Device, DeviceInfo, Fill, Flip, Limits, Mismatches, Span, Telemetry};
use crate::memory::Pattern;

/// The kernels, as NUL-terminated PTX text.
const PTX: &str = concat!(include_str!("../../kernels/stress.ptx"), "\0");

const LIBCUDA: &str = "libcuda.so.1";
const LIBNVML: &str = "libnvidia-ml.so.1";
/// The driver's PTX compiler, which libcuda loads by this name when the
/// kernels are handed to it.
const LIBPTXJIT: &str = "libnvidia-ptxjitcompiler.so.1";
/// Where the driver libraries are when the loader's own search does not find
/// them. The first is where GKE's device plugin mounts the driver.
const LIBRARY_DIRS: [&str; 4] = [
    "/usr/local/nvidia/lib64",
    "/usr/lib/x86_64-linux-gnu",
    "/usr/lib64",
    "/run/nvidia/driver/usr/lib/x86_64-linux-gnu",
];

/// Threads per block of every kernel.
const BLOCK: u32 = 256;
/// Most blocks of a striding kernel (fill, verify, matgen): 16.7 million
/// threads, each taking every 16.7-millionth word.
const MAX_STRIDE_BLOCKS: u64 = 1 << 16;

type CuResult = c_int;
type CuDevice = c_int;
type CuContext = *mut c_void;
type CuModule = *mut c_void;
type CuFunction = *mut c_void;
type CuDevicePtr = u64;

struct Library {
    handle: *mut c_void,
    /// The directory it was found in, when the loader's own search did not
    /// find it.
    dir: Option<&'static str>,
}

impl Library {
    fn open(name: &str) -> Result<Library, String> {
        let dirs = std::iter::once(None).chain(LIBRARY_DIRS.iter().copied().map(Some));
        let mut last = String::new();
        for dir in dirs {
            let path = dir.map_or(name.to_string(), |d| format!("{d}/{name}"));
            let c = CString::new(path).map_err(|e| e.to_string())?;
            // SAFETY: `c` is a valid NUL-terminated string for the call.
            // dlerror returns NULL or a NUL-terminated string that is valid
            // until the next dl call on this thread; it is copied at once.
            unsafe {
                let handle = libc::dlopen(c.as_ptr(), libc::RTLD_NOW | libc::RTLD_GLOBAL);
                if !handle.is_null() {
                    return Ok(Library { handle, dir });
                }
                let e = libc::dlerror();
                if !e.is_null() && last.is_empty() {
                    last = CStr::from_ptr(e).to_string_lossy().into_owned();
                }
            }
        }
        if cfg!(target_env = "musl") {
            return Err(format!(
                "cannot load {name}: this is the static build, which has no dynamic loader; \
                 the GPU stressors need the glibc build (make rs-build-gpu, or the \
                 component-preflight image)"
            ));
        }
        Err(format!(
            "cannot load {name}, so there is no NVIDIA driver in this container ({last})"
        ))
    }

    /// Looks up a function. `T` must be the `unsafe extern "C" fn` type of
    /// the symbol's real signature.
    ///
    /// SAFETY: the caller guarantees that T is a function pointer type that
    /// matches the symbol.
    unsafe fn function<T: Copy>(&self, name: &str) -> Result<T, String> {
        assert_eq!(std::mem::size_of::<T>(), std::mem::size_of::<*mut c_void>());
        let c = CString::new(name).map_err(|e| e.to_string())?;
        let p = libc::dlsym(self.handle, c.as_ptr());
        if p.is_null() {
            return Err(format!("the driver library has no {name}"));
        }
        Ok(std::mem::transmute_copy::<*mut c_void, T>(&p))
    }
}

/// The CUDA driver API functions used, by their exported (versioned) names.
struct CudaApi {
    init: unsafe extern "C" fn(c_uint) -> CuResult,
    driver_version: unsafe extern "C" fn(*mut c_int) -> CuResult,
    error_name: unsafe extern "C" fn(CuResult, *mut *const c_char) -> CuResult,
    device_count: unsafe extern "C" fn(*mut c_int) -> CuResult,
    device_get: unsafe extern "C" fn(*mut CuDevice, c_int) -> CuResult,
    device_name: unsafe extern "C" fn(*mut c_char, c_int, CuDevice) -> CuResult,
    device_uuid: unsafe extern "C" fn(*mut [u8; 16], CuDevice) -> CuResult,
    device_total_mem: unsafe extern "C" fn(*mut usize, CuDevice) -> CuResult,
    device_can_access_peer: unsafe extern "C" fn(*mut c_int, CuDevice, CuDevice) -> CuResult,
    ctx_create: unsafe extern "C" fn(*mut CuContext, c_uint, CuDevice) -> CuResult,
    ctx_destroy: unsafe extern "C" fn(CuContext) -> CuResult,
    ctx_set_current: unsafe extern "C" fn(CuContext) -> CuResult,
    ctx_synchronize: unsafe extern "C" fn() -> CuResult,
    module_load_data: unsafe extern "C" fn(*mut CuModule, *const c_void) -> CuResult,
    module_get_function: unsafe extern "C" fn(*mut CuFunction, CuModule, *const c_char) -> CuResult,
    mem_get_info: unsafe extern "C" fn(*mut usize, *mut usize) -> CuResult,
    mem_alloc: unsafe extern "C" fn(*mut CuDevicePtr, usize) -> CuResult,
    mem_free: unsafe extern "C" fn(CuDevicePtr) -> CuResult,
    memset_d8: unsafe extern "C" fn(CuDevicePtr, u8, usize) -> CuResult,
    memcpy_dtoh: unsafe extern "C" fn(*mut c_void, CuDevicePtr, usize) -> CuResult,
    memcpy_htod: unsafe extern "C" fn(CuDevicePtr, *const c_void, usize) -> CuResult,
    memcpy_dtod: unsafe extern "C" fn(CuDevicePtr, CuDevicePtr, usize) -> CuResult,
    memcpy_peer:
        unsafe extern "C" fn(CuDevicePtr, CuContext, CuDevicePtr, CuContext, usize) -> CuResult,
    #[allow(clippy::type_complexity)]
    launch_kernel: unsafe extern "C" fn(
        CuFunction,
        c_uint,
        c_uint,
        c_uint,
        c_uint,
        c_uint,
        c_uint,
        c_uint,
        *mut c_void,
        *mut *mut c_void,
        *mut *mut c_void,
    ) -> CuResult,
}

impl CudaApi {
    fn load() -> Result<CudaApi, String> {
        let lib = Library::open(LIBCUDA)?;
        if let Some(dir) = lib.dir {
            // libcuda asks the loader for its PTX compiler by bare name,
            // which fails in the same way libcuda's own name did. Loading it
            // from the same directory first makes that later request find
            // the copy already loaded. If this fails, compiling the kernels
            // fails later with an error that says so.
            if let Ok(c) = CString::new(format!("{dir}/{LIBPTXJIT}")) {
                // SAFETY: `c` is a valid NUL-terminated string for the call.
                unsafe { libc::dlopen(c.as_ptr(), libc::RTLD_NOW | libc::RTLD_GLOBAL) };
            }
        }
        // SAFETY: each type is the function's signature in cuda.h. The
        // library is never closed, so the pointers stay valid.
        unsafe {
            Ok(CudaApi {
                init: lib.function("cuInit")?,
                driver_version: lib.function("cuDriverGetVersion")?,
                error_name: lib.function("cuGetErrorName")?,
                device_count: lib.function("cuDeviceGetCount")?,
                device_get: lib.function("cuDeviceGet")?,
                device_name: lib.function("cuDeviceGetName")?,
                device_uuid: lib
                    .function("cuDeviceGetUuid_v2")
                    .or_else(|_| lib.function("cuDeviceGetUuid"))?,
                device_total_mem: lib.function("cuDeviceTotalMem_v2")?,
                device_can_access_peer: lib.function("cuDeviceCanAccessPeer")?,
                ctx_create: lib.function("cuCtxCreate_v2")?,
                ctx_destroy: lib.function("cuCtxDestroy_v2")?,
                ctx_set_current: lib.function("cuCtxSetCurrent")?,
                ctx_synchronize: lib.function("cuCtxSynchronize")?,
                module_load_data: lib.function("cuModuleLoadData")?,
                module_get_function: lib.function("cuModuleGetFunction")?,
                mem_get_info: lib.function("cuMemGetInfo_v2")?,
                mem_alloc: lib.function("cuMemAlloc_v2")?,
                mem_free: lib.function("cuMemFree_v2")?,
                memset_d8: lib.function("cuMemsetD8_v2")?,
                memcpy_dtoh: lib.function("cuMemcpyDtoH_v2")?,
                memcpy_htod: lib.function("cuMemcpyHtoD_v2")?,
                memcpy_dtod: lib.function("cuMemcpyDtoD_v2")?,
                memcpy_peer: lib.function("cuMemcpyPeer")?,
                launch_kernel: lib.function("cuLaunchKernel")?,
            })
        }
    }

    /// Turns a CUresult into an error that names it.
    fn check(&self, what: &str, code: CuResult) -> Result<(), String> {
        if code == 0 {
            return Ok(());
        }
        let mut name: *const c_char = ptr::null();
        // SAFETY: cuGetErrorName writes a pointer to a static string, or
        // leaves NULL for a code it does not know.
        let text = unsafe {
            (self.error_name)(code, &mut name);
            if name.is_null() {
                "unknown error".to_string()
            } else {
                CStr::from_ptr(name).to_string_lossy().into_owned()
            }
        };
        Err(format!("{what}: {text} ({code})"))
    }
}

type NvmlDevice = *mut c_void;

#[repr(C)]
struct NvmlUtilization {
    gpu: c_uint,
    memory: c_uint,
}

type NvmlGetU32 = unsafe extern "C" fn(NvmlDevice, *mut c_uint) -> c_int;

/// The NVML functions used. Those a driver may lack are optional.
struct NvmlApi {
    by_uuid: unsafe extern "C" fn(*const c_char, *mut NvmlDevice) -> c_int,
    index: NvmlGetU32,
    temperature: Option<unsafe extern "C" fn(NvmlDevice, c_int, *mut c_uint) -> c_int>,
    power_usage: Option<NvmlGetU32>,
    throttle_reasons: Option<unsafe extern "C" fn(NvmlDevice, *mut u64) -> c_int>,
    utilization: Option<unsafe extern "C" fn(NvmlDevice, *mut NvmlUtilization) -> c_int>,
    temperature_threshold: Option<unsafe extern "C" fn(NvmlDevice, c_int, *mut c_uint) -> c_int>,
    power_limit: Option<NvmlGetU32>,
}

impl NvmlApi {
    fn load() -> Result<NvmlApi, String> {
        let lib = Library::open(LIBNVML)?;
        // SAFETY: each type is the function's signature in nvml.h. The
        // library is never closed.
        unsafe {
            let init: unsafe extern "C" fn() -> c_int = lib.function("nvmlInit_v2")?;
            let code = init();
            if code != 0 {
                return Err(format!("nvmlInit_v2 failed with NVML error {code}"));
            }
            Ok(NvmlApi {
                by_uuid: lib.function("nvmlDeviceGetHandleByUUID")?,
                index: lib.function("nvmlDeviceGetIndex")?,
                temperature: lib.function("nvmlDeviceGetTemperature").ok(),
                power_usage: lib.function("nvmlDeviceGetPowerUsage").ok(),
                throttle_reasons: lib
                    .function("nvmlDeviceGetCurrentClocksThrottleReasons")
                    .or_else(|_| lib.function("nvmlDeviceGetCurrentClocksEventReasons"))
                    .ok(),
                utilization: lib.function("nvmlDeviceGetUtilizationRates").ok(),
                temperature_threshold: lib.function("nvmlDeviceGetTemperatureThreshold").ok(),
                power_limit: lib.function("nvmlDeviceGetEnforcedPowerLimit").ok(),
            })
        }
    }
}

/// NVML_TEMPERATURE_GPU.
const NVML_TEMPERATURE_GPU: c_int = 0;
/// NVML_TEMPERATURE_THRESHOLD_SLOWDOWN.
const NVML_THRESHOLD_SLOWDOWN: c_int = 1;

struct Gpu {
    device: CuDevice,
    nvml: Option<NvmlDevice>,
}

/// The node's GPUs through the driver.
pub struct Cuda {
    api: Arc<CudaApi>,
    nvml: Option<NvmlApi>,
    /// Why there is no NVML, when there is none.
    nvml_error: String,
    driver_version: i32,
    infos: Vec<DeviceInfo>,
    gpus: Vec<Gpu>,
}

// SAFETY: the raw pointers are NVML device handles, which NVML documents as
// usable from any thread; the CUDA device ordinals are plain integers.
unsafe impl Send for Cuda {}
unsafe impl Sync for Cuda {}

fn format_uuid(b: &[u8; 16]) -> String {
    let hex: String = b.iter().map(|x| format!("{x:02x}")).collect();
    format!(
        "GPU-{}-{}-{}-{}-{}",
        &hex[0..8],
        &hex[8..12],
        &hex[12..16],
        &hex[16..20],
        &hex[20..32]
    )
}

impl Cuda {
    /// Loads the driver and lists the GPUs. The error says what is missing.
    pub fn open() -> Result<Cuda, String> {
        let api = CudaApi::load()?;
        let mut driver_version: c_int = 0;
        let mut count: c_int = 0;
        // SAFETY: both out-parameters are live locals.
        unsafe {
            api.check("cuInit", (api.init)(0))
                .map_err(|e| format!("the NVIDIA driver could not be initialised: {e}"))?;
            api.check(
                "cuDriverGetVersion",
                (api.driver_version)(&mut driver_version),
            )?;
            api.check("cuDeviceGetCount", (api.device_count)(&mut count))?;
        }
        if count <= 0 {
            return Err("the NVIDIA driver reports no GPU".into());
        }
        let (nvml, nvml_error) = match NvmlApi::load() {
            Ok(n) => (Some(n), String::new()),
            Err(e) => (None, e),
        };

        let mut found: Vec<(DeviceInfo, Gpu)> = Vec::new();
        for ordinal in 0..count {
            let mut device: CuDevice = 0;
            let mut name = [0 as c_char; 256];
            let mut uuid = [0u8; 16];
            let mut total: usize = 0;
            // SAFETY: the out-parameters are live locals, and the name
            // buffer's length is passed with it; the driver terminates it.
            let name = unsafe {
                api.check("cuDeviceGet", (api.device_get)(&mut device, ordinal))?;
                api.check(
                    "cuDeviceGetName",
                    (api.device_name)(name.as_mut_ptr(), name.len() as c_int - 1, device),
                )?;
                api.check("cuDeviceGetUuid", (api.device_uuid)(&mut uuid, device))?;
                api.check(
                    "cuDeviceTotalMem",
                    (api.device_total_mem)(&mut total, device),
                )?;
                CStr::from_ptr(name.as_ptr()).to_string_lossy().into_owned()
            };
            let uuid = format_uuid(&uuid);
            let mut index = ordinal as usize;
            let mut handle = None;
            if let Some(n) = &nvml {
                let c = CString::new(uuid.clone()).map_err(|e| e.to_string())?;
                let mut h: NvmlDevice = ptr::null_mut();
                let mut i: c_uint = 0;
                // SAFETY: `c` is NUL-terminated, the out-parameters are live
                // locals, and `h` is only used after NVML returned success.
                unsafe {
                    if (n.by_uuid)(c.as_ptr(), &mut h) == 0 {
                        handle = Some(h);
                        if (n.index)(h, &mut i) == 0 {
                            index = i as usize;
                        }
                    }
                }
            }
            found.push((
                DeviceInfo {
                    index,
                    name,
                    uuid,
                    total_bytes: total as u64,
                },
                Gpu {
                    device,
                    nvml: handle,
                },
            ));
        }
        // Compile the kernels once now. If the driver cannot (no PTX
        // compiler in the container, a driver too old for the PTX), no GPU
        // check can run, and that is a fact about the installation: it must
        // not be reported later as every GPU having failed. A GPU whose
        // context cannot even be created is left for the stressors to report.
        let api = Arc::new(api);
        for (_, gpu) in &found {
            match CudaDevice::open(api.clone(), gpu.device) {
                Ok(_) => break,
                Err(OpenError::Kernels(e)) => {
                    return Err(format!("the NVIDIA driver cannot compile the kernels: {e}"))
                }
                Err(OpenError::Device(_)) => {}
            }
        }
        found.sort_by_key(|(info, _)| info.index);
        if found.windows(2).any(|w| w[0].0.index == w[1].0.index) {
            return Err("two GPUs have the same NVML index".into());
        }
        let (infos, gpus) = found.into_iter().unzip();
        Ok(Cuda {
            api,
            nvml,
            nvml_error,
            driver_version,
            infos,
            gpus,
        })
    }

    /// Why `telemetry` returns None, when it does.
    pub fn nvml_error(&self) -> &str {
        &self.nvml_error
    }

    fn nvml_handle(&self, at: usize) -> Option<(&NvmlApi, NvmlDevice)> {
        Some((self.nvml.as_ref()?, self.gpus.get(at)?.nvml?))
    }
}

impl Backend for Cuda {
    type Device = CudaDevice;

    fn description(&self) -> String {
        format!(
            "CUDA driver API {}.{}{}",
            self.driver_version / 1000,
            (self.driver_version % 1000) / 10,
            if self.nvml.is_some() {
                ", NVML"
            } else {
                ", no NVML"
            }
        )
    }

    fn devices(&self) -> &[DeviceInfo] {
        &self.infos
    }

    fn open(&self, at: usize) -> Result<CudaDevice, String> {
        let gpu = self.gpus.get(at).ok_or("no such GPU")?;
        CudaDevice::open(self.api.clone(), gpu.device).map_err(|e| match e {
            OpenError::Device(e) | OpenError::Kernels(e) => e,
        })
    }

    fn telemetry(&self, at: usize) -> Option<Telemetry> {
        let (n, h) = self.nvml_handle(at)?;
        let mut t = Telemetry::default();
        // SAFETY: `h` is a handle NVML gave for this device, and every
        // out-parameter is a live local of the type nvml.h declares.
        unsafe {
            let mut v: c_uint = 0;
            if n.temperature
                .is_some_and(|f| f(h, NVML_TEMPERATURE_GPU, &mut v) == 0)
            {
                t.temperature_c = Some(f64::from(v));
            }
            if n.power_usage.is_some_and(|f| f(h, &mut v) == 0) {
                t.power_w = Some(f64::from(v) / 1000.0);
            }
            let mut reasons: u64 = 0;
            if n.throttle_reasons.is_some_and(|f| f(h, &mut reasons) == 0) {
                t.throttle_reasons = Some(reasons);
            }
            let mut u = NvmlUtilization { gpu: 0, memory: 0 };
            if n.utilization.is_some_and(|f| f(h, &mut u) == 0) {
                t.utilization_pct = Some(f64::from(u.gpu));
            }
        }
        Some(t)
    }

    fn limits(&self, at: usize) -> Limits {
        let mut l = Limits::default();
        let Some((n, h)) = self.nvml_handle(at) else {
            return l;
        };
        // SAFETY: as in `telemetry`.
        unsafe {
            let mut v: c_uint = 0;
            if n.temperature_threshold
                .is_some_and(|f| f(h, NVML_THRESHOLD_SLOWDOWN, &mut v) == 0)
            {
                l.slowdown_temp_c = Some(f64::from(v));
            }
            if n.power_limit.is_some_and(|f| f(h, &mut v) == 0) {
                l.power_limit_w = Some(f64::from(v) / 1000.0);
            }
        }
        l
    }

    fn peer_access(&self, from: usize, to: usize) -> Option<bool> {
        let (a, b) = (self.gpus.get(from)?, self.gpus.get(to)?);
        let mut can: c_int = 0;
        // SAFETY: the out-parameter is a live local.
        let code = unsafe { (self.api.device_can_access_peer)(&mut can, a.device, b.device) };
        (code == 0).then_some(can != 0)
    }

    fn copy_peer(
        &self,
        dst: &mut CudaDevice,
        dst_buf: Buf,
        src: &mut CudaDevice,
        src_buf: Buf,
        bytes: u64,
    ) -> Result<(), String> {
        dst.owns(dst_buf, 0, bytes)?;
        src.owns(src_buf, 0, bytes)?;
        let api = &self.api;
        // SAFETY: both ranges were just checked against allocations that
        // belong to the two live contexts.
        unsafe {
            api.check("cuCtxSetCurrent", (api.ctx_set_current)(dst.ctx))?;
            api.check(
                "cuMemcpyPeer",
                (api.memcpy_peer)(
                    dst_buf.handle,
                    dst.ctx,
                    src_buf.handle,
                    src.ctx,
                    bytes as usize,
                ),
            )?;
            api.check("cuCtxSynchronize", (api.ctx_synchronize)())?;
            api.check("cuCtxSetCurrent", (api.ctx_set_current)(src.ctx))?;
            api.check("cuCtxSynchronize", (api.ctx_synchronize)())
        }
    }
}

/// Why a device could not be opened.
enum OpenError {
    /// The GPU would not give a context or memory.
    Device(String),
    /// The driver would not compile or load the kernels, which says nothing
    /// about the GPU.
    Kernels(String),
}

/// The buffers of the matmul kernel for one matrix size.
struct Matrices {
    n: u32,
    a: Buf,
    bt: Buf,
    rows: Buf,
}

/// One GPU with its own context and the kernels loaded.
pub struct CudaDevice {
    api: Arc<CudaApi>,
    ctx: CuContext,
    fill: CuFunction,
    verify: CuFunction,
    matgen: CuFunction,
    matmul: CuFunction,
    /// Every live allocation, so that a `Buf` can be checked before use.
    allocations: Vec<Buf>,
    /// Where the verify kernel reports: a count and MAX_LISTED pairs.
    verify_out: Buf,
    matrices: Option<Matrices>,
}

// SAFETY: a CUDA context may be used from any thread once it is made current
// there, which every method does first; the device is never shared (methods
// take &mut self).
unsafe impl Send for CudaDevice {}

fn pattern_code(p: Pattern) -> u32 {
    match p {
        Pattern::WalkingOnes => 0,
        Pattern::Address => 1,
        Pattern::Random => 2,
    }
}

fn stride_blocks(words: u64) -> u32 {
    words.div_ceil(u64::from(BLOCK)).clamp(1, MAX_STRIDE_BLOCKS) as u32
}

impl CudaDevice {
    fn open(api: Arc<CudaApi>, device: CuDevice) -> Result<CudaDevice, OpenError> {
        let mut ctx: CuContext = ptr::null_mut();
        // SAFETY: the out-parameter is a live local.
        unsafe {
            api.check("cuCtxCreate", (api.ctx_create)(&mut ctx, 0, device))
                .map_err(OpenError::Device)?
        };
        // From here the context is owned by `dev`, whose Drop destroys it.
        let mut dev = CudaDevice {
            api,
            ctx,
            fill: ptr::null_mut(),
            verify: ptr::null_mut(),
            matgen: ptr::null_mut(),
            matmul: ptr::null_mut(),
            allocations: Vec::new(),
            verify_out: Buf {
                handle: 0,
                bytes: 0,
            },
            matrices: None,
        };
        let mut module: CuModule = ptr::null_mut();
        // SAFETY: PTX is NUL-terminated text that outlives the call, and the
        // out-parameter is a live local.
        unsafe {
            dev.api
                .check(
                    "cuModuleLoadData",
                    (dev.api.module_load_data)(&mut module, PTX.as_ptr().cast()),
                )
                .map_err(OpenError::Kernels)?;
        }
        let function = |name| dev.function(module, name).map_err(OpenError::Kernels);
        let (fill, verify) = (function("ncp_fill")?, function("ncp_verify")?);
        let (matgen, matmul) = (function("ncp_matgen")?, function("ncp_matmul")?);
        (dev.fill, dev.verify, dev.matgen, dev.matmul) = (fill, verify, matgen, matmul);
        dev.verify_out = dev
            .alloc(8 * (1 + 2 * super::MAX_LISTED as u64))
            .map_err(OpenError::Device)?;
        Ok(dev)
    }

    fn function(&self, module: CuModule, name: &str) -> Result<CuFunction, String> {
        let c = CString::new(name).map_err(|e| e.to_string())?;
        let mut f: CuFunction = ptr::null_mut();
        // SAFETY: `c` is NUL-terminated and the out-parameter is a live local.
        unsafe {
            self.api.check(
                name,
                (self.api.module_get_function)(&mut f, module, c.as_ptr()),
            )?;
        }
        Ok(f)
    }

    fn current(&self) -> Result<(), String> {
        // SAFETY: the context is live until Drop.
        unsafe {
            self.api
                .check("cuCtxSetCurrent", (self.api.ctx_set_current)(self.ctx))
        }
    }

    /// Checks that words [at, at + words) of `buf` are inside an allocation
    /// of this device.
    fn owns(&self, buf: Buf, at_byte: u64, bytes: u64) -> Result<(), String> {
        let end = at_byte.checked_add(bytes);
        if self.allocations.contains(&buf) && end.is_some_and(|e| e <= buf.bytes) {
            Ok(())
        } else {
            Err(format!(
                "internal error: bytes {at_byte}+{bytes} are outside the device buffer"
            ))
        }
    }

    fn span(&self, span: Span) -> Result<CuDevicePtr, String> {
        let bytes = span.words.checked_mul(8).ok_or("span too large")?;
        let at = span.at.checked_mul(8).ok_or("span too large")?;
        self.owns(span.buf, at, bytes)?;
        Ok(span.buf.handle + at)
    }

    /// Runs a kernel over `blocks` blocks and waits for it.
    ///
    /// SAFETY: `params` must point to live values whose types and order are
    /// the kernel's parameters, and any device pointer among them must
    /// address memory the kernel may touch.
    unsafe fn launch(
        &self,
        what: &str,
        f: CuFunction,
        blocks: u32,
        params: &mut [*mut c_void],
    ) -> Result<(), String> {
        self.api.check(
            what,
            (self.api.launch_kernel)(
                f,
                blocks,
                1,
                1,
                BLOCK,
                1,
                1,
                0,
                ptr::null_mut(),
                params.as_mut_ptr(),
                ptr::null_mut(),
            ),
        )?;
        self.api.check(what, (self.api.ctx_synchronize)())
    }

    fn download(&self, buf: Buf, words: usize) -> Result<Vec<u64>, String> {
        self.owns(buf, 0, words as u64 * 8)?;
        let mut out = vec![0u64; words];
        // SAFETY: `out` has room for words * 8 bytes, and the device range
        // was checked.
        unsafe {
            self.api.check(
                "cuMemcpyDtoH",
                (self.api.memcpy_dtoh)(out.as_mut_ptr().cast(), buf.handle, words * 8),
            )?;
        }
        Ok(out)
    }

    fn matrices(&mut self, n: u32) -> Result<(Buf, Buf, Buf), String> {
        if let Some(m) = self.matrices.take_if(|m| m.n != n) {
            for b in [m.a, m.bt, m.rows] {
                self.release(b);
            }
        }
        if self.matrices.is_none() {
            let bytes = 8 * u64::from(n) * u64::from(n);
            let a = self.alloc(bytes)?;
            let bt = self.alloc(bytes)?;
            let rows = self.alloc(8 * u64::from(n))?;
            self.matrices = Some(Matrices { n, a, bt, rows });
        }
        let m = self.matrices.as_ref().expect("just set");
        Ok((m.a, m.bt, m.rows))
    }
}

fn arg<T>(value: &mut T) -> *mut c_void {
    (value as *mut T).cast()
}

impl Device for CudaDevice {
    fn free_bytes(&mut self) -> Result<u64, String> {
        self.current()?;
        let (mut free, mut total) = (0usize, 0usize);
        // SAFETY: both out-parameters are live locals.
        unsafe {
            self.api.check(
                "cuMemGetInfo",
                (self.api.mem_get_info)(&mut free, &mut total),
            )?;
        }
        Ok(free as u64)
    }

    fn alloc(&mut self, bytes: u64) -> Result<Buf, String> {
        if bytes == 0 {
            return Err("cannot allocate 0 bytes of device memory".into());
        }
        self.current()?;
        let mut handle: CuDevicePtr = 0;
        // SAFETY: the out-parameter is a live local.
        unsafe {
            self.api.check(
                &format!("cuMemAlloc of {bytes} bytes"),
                (self.api.mem_alloc)(&mut handle, bytes as usize),
            )?;
        }
        let buf = Buf { handle, bytes };
        self.allocations.push(buf);
        Ok(buf)
    }

    fn release(&mut self, buf: Buf) {
        if let Some(at) = self.allocations.iter().position(|b| *b == buf) {
            self.allocations.swap_remove(at);
            // SAFETY: the buffer was allocated by this context and, having
            // just left `allocations`, is freed exactly once.
            unsafe {
                if self.current().is_ok() {
                    (self.api.mem_free)(buf.handle);
                }
            }
        }
    }

    fn fill(&mut self, span: Span, fill: Fill) -> Result<(), String> {
        let mut buf = self.span(span)?;
        let (mut base, mut count) = (span.index_base, span.words);
        let (mut pattern, mut inverted) = (pattern_code(fill.pattern), u32::from(fill.inverted));
        let mut seed = fill.seed;
        self.current()?;
        let mut params = [
            arg(&mut buf),
            arg(&mut base),
            arg(&mut count),
            arg(&mut pattern),
            arg(&mut inverted),
            arg(&mut seed),
        ];
        // SAFETY: the parameters are ncp_fill's, in order, and the kernel
        // writes only buf[0..count), which `span` checked.
        unsafe {
            self.launch(
                "ncp_fill",
                self.fill,
                stride_blocks(span.words),
                &mut params,
            )
        }
    }

    fn verify(&mut self, span: Span, fill: Fill, max_listed: usize) -> Result<Mismatches, String> {
        let mut buf = self.span(span)?;
        let (mut base, mut count) = (span.index_base, span.words);
        let (mut pattern, mut inverted) = (pattern_code(fill.pattern), u32::from(fill.inverted));
        let mut seed = fill.seed;
        let listed = max_listed.min(super::MAX_LISTED);
        let mut max = listed as u32;
        let mut out = self.verify_out.handle;
        self.current()?;
        // SAFETY: verify_out is a live allocation of the size passed.
        unsafe {
            self.api.check(
                "cuMemsetD8",
                (self.api.memset_d8)(out, 0, self.verify_out.bytes as usize),
            )?;
        }
        let mut params = [
            arg(&mut buf),
            arg(&mut base),
            arg(&mut count),
            arg(&mut pattern),
            arg(&mut inverted),
            arg(&mut seed),
            arg(&mut out),
            arg(&mut max),
        ];
        // SAFETY: the parameters are ncp_verify's, in order. The kernel
        // reads buf[0..count), which `span` checked, and writes at most
        // 1 + 2 * max words of verify_out, which holds 1 + 2 * MAX_LISTED.
        unsafe {
            self.launch(
                "ncp_verify",
                self.verify,
                stride_blocks(span.words),
                &mut params,
            )?
        };
        let raw = self.download(self.verify_out, 1 + 2 * listed)?;
        let count = raw[0];
        let listed = raw[1..]
            .as_chunks::<2>()
            .0
            .iter()
            .take(count.min(listed as u64) as usize)
            .map(|p| (p[0], p[1]))
            .collect();
        Ok(Mismatches { count, listed })
    }

    fn xor_word(&mut self, buf: Buf, word: u64, mask: u64) -> Result<(), String> {
        self.owns(buf, word.checked_mul(8).ok_or("word out of range")?, 8)?;
        self.current()?;
        let at = buf.handle + word * 8;
        let mut value = 0u64;
        // SAFETY: the 8 device bytes were checked, and `value` is 8 bytes.
        unsafe {
            self.api.check(
                "cuMemcpyDtoH",
                (self.api.memcpy_dtoh)(arg(&mut value), at, 8),
            )?;
            value ^= mask;
            self.api.check(
                "cuMemcpyHtoD",
                (self.api.memcpy_htod)(at, arg(&mut value).cast_const(), 8),
            )
        }
    }

    fn copy(&mut self, buf: Buf, dst: u64, src: u64, words: u64) -> Result<(), String> {
        let bytes = words.checked_mul(8).ok_or("copy too large")?;
        let (dst, src) = (
            dst.checked_mul(8).ok_or("copy out of range")?,
            src.checked_mul(8).ok_or("copy out of range")?,
        );
        self.owns(buf, dst, bytes)?;
        self.owns(buf, src, bytes)?;
        self.current()?;
        // SAFETY: both ranges were checked against the allocation.
        unsafe {
            self.api.check(
                "cuMemcpyDtoD",
                (self.api.memcpy_dtod)(buf.handle + dst, buf.handle + src, bytes as usize),
            )?;
            self.api
                .check("cuCtxSynchronize", (self.api.ctx_synchronize)())
        }
    }

    fn matmul(&mut self, n: u32, seed: u64, flip: Option<Flip>) -> Result<Vec<u64>, String> {
        if n == 0 || n > super::workload::MAX_N {
            return Err(format!("matrix size {n} is out of range"));
        }
        let (a, bt, rows) = self.matrices(n)?;
        let elements = u64::from(n) * u64::from(n);
        let (mut pa, mut pb, mut pr) = (a.handle, bt.handle, rows.handle);
        let (mut n_arg, mut seed_arg) = (n, seed);
        let (mut flip_index, mut flip_mask) = flip.map_or((0, 0), |f| (f.element, f.mask));
        self.current()?;
        let mut gen = [
            arg(&mut pa),
            arg(&mut pb),
            arg(&mut pr),
            arg(&mut n_arg),
            arg(&mut seed_arg),
        ];
        let mut mul = [
            arg(&mut pa),
            arg(&mut pb),
            arg(&mut pr),
            arg(&mut n_arg),
            arg(&mut flip_index),
            arg(&mut flip_mask),
        ];
        // SAFETY: the parameters are those of ncp_matgen and ncp_matmul, in
        // order. Both kernels index a and bt below n * n and rows below n,
        // which is what `matrices` allocated. ncp_matmul runs one thread per
        // element, and n * n / BLOCK fits in u32 because n <= MAX_N.
        unsafe {
            self.launch("ncp_matgen", self.matgen, stride_blocks(elements), &mut gen)?;
            self.launch(
                "ncp_matmul",
                self.matmul,
                elements.div_ceil(u64::from(BLOCK)) as u32,
                &mut mul,
            )?;
        }
        self.download(rows, n as usize)
    }
}

impl Drop for CudaDevice {
    fn drop(&mut self) {
        // SAFETY: the context is live and destroyed exactly once; destroying
        // it frees its module and any allocation still listed.
        unsafe {
            (self.api.ctx_destroy)(self.ctx);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn uuid_is_formatted_like_nvml() {
        let b: [u8; 16] = [
            0x75, 0xbf, 0x06, 0xde, 0x15, 0xcc, 0xfc, 0xf3, 0xf4, 0x01, 0xd4, 0x99, 0x04, 0xe3,
            0xa2, 0x30,
        ];
        assert_eq!(format_uuid(&b), "GPU-75bf06de-15cc-fcf3-f401-d49904e3a230");
    }

    #[test]
    fn the_embedded_ptx_has_every_kernel() {
        assert!(PTX.ends_with('\0'));
        for kernel in ["ncp_fill", "ncp_verify", "ncp_matgen", "ncp_matmul"] {
            assert!(PTX.contains(&format!(".entry {kernel}")), "{kernel}");
        }
        // --fmad=false: a fused multiply-add would break the known answer.
        assert!(!PTX.contains("fma."));
    }

    #[test]
    fn striding_kernels_have_a_bounded_grid() {
        assert_eq!(stride_blocks(1), 1);
        assert_eq!(stride_blocks(257), 2);
        assert_eq!(stride_blocks(u64::MAX), MAX_STRIDE_BLOCKS as u32);
    }

    /// On a machine with no NVIDIA driver, which is every machine the tests
    /// run on, opening fails with a message rather than crashing.
    #[test]
    fn opening_without_a_driver_is_an_error_not_a_crash() {
        match Cuda::open() {
            Err(e) => assert!(e.contains("libcuda.so.1") || e.contains("driver"), "{e}"),
            Ok(c) => assert!(!c.devices().is_empty()),
        }
    }
}
