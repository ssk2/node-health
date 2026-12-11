// The GPU kernels of node-component-preflight.
//
// This file is compiled to PTX once, with nvcc, and the PTX text
// (stress.ptx, next to this file) is embedded in the binary and handed to the
// NVIDIA driver at run time (cuModuleLoadData), so no CUDA toolkit is needed
// where the binary runs. After any change here run `make rs-ptx` from the
// repository root and commit both files; the unit tests compare the Rust
// reference in src/gpu/workload.rs with nothing but itself, so a kernel that
// drifts from the reference is caught only on a GPU, by the known answer.
//
// It must be compiled with --fmad=false: the floating-point part of
// ncp_matmul is bit-exact against the CPU reference only when a*b+c is a
// rounded multiply followed by a rounded add, never a fused multiply-add.

typedef unsigned long long u64;
typedef unsigned int u32;

#define GOLDEN 0x9E3779B97F4A7C15ULL

// The SplitMix64 finaliser. Same as prng::mix64.
static __device__ __forceinline__ u64 mix64(u64 z) {
    z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9ULL;
    z = (z ^ (z >> 27)) * 0x94D049BB133111EBULL;
    return z ^ (z >> 31);
}

// Same as prng::stream.
static __device__ __forceinline__ u64 stream(u64 seed, u64 index) {
    return mix64(seed ^ ((index + 1ULL) * GOLDEN));
}

// Same as memory::Pattern::word. pattern: 0 walking ones, 1 address in
// address, 2 random from the seed.
static __device__ __forceinline__ u64 pattern_word(u32 pattern, u64 index, u64 seed, u32 inverted) {
    u64 w;
    if (pattern == 0) {
        w = 1ULL << (index & 63ULL);
    } else if (pattern == 1) {
        w = index * 8ULL;
    } else {
        w = stream(seed, index);
    }
    return inverted ? ~w : w;
}

// Writes the pattern over buf[0..count). Word i of buf holds the pattern
// word of index base + i. Every thread strides through the buffer, so the
// grid size does not depend on count.
extern "C" __global__ void ncp_fill(u64 *buf, u64 base, u64 count, u32 pattern, u32 inverted, u64 seed) {
    u64 threads = (u64)gridDim.x * blockDim.x;
    for (u64 i = (u64)blockIdx.x * blockDim.x + threadIdx.x; i < count; i += threads) {
        buf[i] = pattern_word(pattern, base + i, seed, inverted);
    }
}

// Compares buf[0..count) with the pattern. out[0] counts the words that
// differ; the first max_listed to be found (in no particular order) are
// recorded as pairs out[1 + 2k] = index in the pattern (base + i) and
// out[2 + 2k] = the word read. out must be zero on entry.
extern "C" __global__ void ncp_verify(const u64 *buf, u64 base, u64 count, u32 pattern, u32 inverted,
                                      u64 seed, u64 *out, u32 max_listed) {
    u64 threads = (u64)gridDim.x * blockDim.x;
    for (u64 i = (u64)blockIdx.x * blockDim.x + threadIdx.x; i < count; i += threads) {
        u64 actual = buf[i];
        if (actual != pattern_word(pattern, base + i, seed, inverted)) {
            u64 slot = atomicAdd(out, 1ULL);
            if (slot < (u64)max_listed) {
                out[1 + 2 * slot] = base + i;
                out[2 + 2 * slot] = actual;
            }
        }
    }
}

// The inputs of one matmul round: A in row order and B transposed, n x n
// each, every word from the seed. Clears the n row sums.
extern "C" __global__ void ncp_matgen(u64 *a, u64 *bt, u64 *rows, u32 n, u64 seed) {
    u64 threads = (u64)gridDim.x * blockDim.x;
    u64 count = (u64)n * n;
    for (u64 i = (u64)blockIdx.x * blockDim.x + threadIdx.x; i < count; i += threads) {
        a[i] = stream(seed, i);
        bt[i] = stream(~seed, i);
        if (i < (u64)n) {
            rows[i] = 0ULL;
        }
    }
}

// One matmul round: C = A x B three times over, in wrapping 64-bit integers,
// in double and in float, one thread per element of C. The float inputs are
// the top 53 (24) bits of the integer ones scaled to [-0.5, 0.5), which is
// exact. Element (i, j) folds its three results into one word, and the words
// of row i are added into rows[i]; addition commutes, so the order in which
// threads finish does not matter. flip_index and flip_mask inject a fault:
// the element with that index has its word XORed with the mask (pass a mask
// of 0 for none).
extern "C" __global__ void ncp_matmul(const u64 *a, const u64 *bt, u64 *rows, u32 n, u64 flip_index,
                                      u64 flip_mask) {
    u64 t = (u64)blockIdx.x * blockDim.x + threadIdx.x;
    if (t >= (u64)n * n) {
        return;
    }
    u32 i = (u32)(t / n);
    u32 j = (u32)(t % n);
    const u64 *ar = a + (u64)i * n;
    const u64 *br = bt + (u64)j * n;
    u64 si = 0ULL;
    double sd = 0.0;
    float sf = 0.0f;
    for (u32 k = 0; k < n; k++) {
        u64 x = ar[k];
        u64 y = br[k];
        si += x * y;
        double xd = (double)(x >> 11) * 1.1102230246251565404e-16 - 0.5; // 2^-53
        double yd = (double)(y >> 11) * 1.1102230246251565404e-16 - 0.5;
        sd += xd * yd;
        float xf = (float)(x >> 40) * 5.9604644775390625e-08f - 0.5f; // 2^-24
        float yf = (float)(y >> 40) * 5.9604644775390625e-08f - 0.5f;
        sf += xf * yf;
    }
    u64 e = si ^ (u64)__double_as_longlong(sd) ^ ((u64)__float_as_uint(sf) << 32);
    if (t == flip_index) {
        e ^= flip_mask;
    }
    atomicAdd(rows + i, mix64(e ^ mix64(t)));
}
