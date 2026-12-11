//! The CPU reference of the matmul kernel (`ncp_matgen` and `ncp_matmul` in
//! kernels/stress.cu), and the digests built from it.
//!
//! A round multiplies two n x n matrices three times over: in wrapping
//! 64-bit integers, in f64 and in f32. Every input word comes from the seed.
//! The float inputs are the top 53 (24) bits of the integer ones scaled to
//! [-0.5, 0.5), which is exact, and each dot product is a chain of one
//! rounded multiply and one rounded add per term in a fixed order. IEEE 754
//! fixes those results; Rust never contracts a*b+c into a fused
//! multiply-add, and the kernels are compiled with --fmad=false, so a
//! correct GPU and a correct CPU arrive at the same bits. That is what lets
//! the known answers below be computed here and checked on the GPU.
//!
//! A cycle is `rounds` rounds, each with its own seed, folded into one
//! digest. The stressors run cycles over and over; every one must give the
//! same digest.

use crate::prng::{mix64, stream};

use super::{Device, Flip};

pub const DEFAULT_SEED: u64 = 1;
pub const DEFAULT_N: u32 = 1024;
pub const DEFAULT_ROUNDS: u64 = 64;
/// A quick cycle with a known answer, for tests.
pub const SHORT_N: u32 = 64;
pub const SHORT_ROUNDS: u64 = 4;
/// The soak's cycle. Matrices this large do not fit in the GPU's cache, so
/// the memory works as hard as the cores: on an H100 this draws about 665 W
/// of the 700 W limit, where the 1024 cycle draws about 440 W.
pub const SOAK_N: u32 = 4096;
pub const SOAK_ROUNDS: u64 = 4;
/// The kernel indexes elements with n * n and the buffers are 16 n^2 bytes.
pub const MAX_N: u32 = 16384;

/// Cycle digests as (seed, n, rounds, digest), computed on a CPU by
/// `reference_cycle` (`node-component-preflight --gpu-digest`). A real H100
/// computed the same digests for the default and the soak cycle (see
/// testdata/h100/). Regenerate after any change to the workload, here and in
/// kernels/stress.cu together.
const KNOWN_ANSWERS: [(u64, u32, u64, u64); 3] = [
    (DEFAULT_SEED, SHORT_N, SHORT_ROUNDS, 0xE33A_46BC_3B40_FF6B),
    (
        DEFAULT_SEED,
        DEFAULT_N,
        DEFAULT_ROUNDS,
        0x6FCA_0421_83AC_2EA9,
    ),
    (DEFAULT_SEED, SOAK_N, SOAK_ROUNDS, 0x1CA3_2CF8_DB0F_C149),
];

pub fn known_answer(seed: u64, n: u32, rounds: u64) -> Option<u64> {
    KNOWN_ANSWERS
        .iter()
        .find(|(s, m, r, _)| *s == seed && *m == n && *r == rounds)
        .map(|(_, _, _, d)| *d)
}

const TWO_POW_MINUS_53: f64 = 1.0 / (1u64 << 53) as f64;
const TWO_POW_MINUS_24: f32 = 1.0 / (1u32 << 24) as f32;

/// The inputs of a round: A in row order, and B transposed.
pub fn inputs(n: u32, seed: u64) -> (Vec<u64>, Vec<u64>) {
    let count = u64::from(n) * u64::from(n);
    let a = (0..count).map(|i| stream(seed, i)).collect();
    let bt = (0..count).map(|i| stream(!seed, i)).collect();
    (a, bt)
}

/// The word of one element of C: its three dot products folded together.
#[inline]
pub fn element(a_row: &[u64], bt_row: &[u64]) -> u64 {
    let mut si = 0u64;
    let mut sd = 0.0f64;
    let mut sf = 0.0f32;
    for (x, y) in a_row.iter().zip(bt_row) {
        si = si.wrapping_add(x.wrapping_mul(*y));
        let xd = (x >> 11) as f64 * TWO_POW_MINUS_53 - 0.5;
        let yd = (y >> 11) as f64 * TWO_POW_MINUS_53 - 0.5;
        sd += xd * yd;
        let xf = (x >> 40) as f32 * TWO_POW_MINUS_24 - 0.5;
        let yf = (y >> 40) as f32 * TWO_POW_MINUS_24 - 0.5;
        sf += xf * yf;
    }
    si ^ sd.to_bits() ^ (u64::from(sf.to_bits()) << 32)
}

/// What an element adds to its row's sum.
#[inline]
pub fn contribution(element: u64, index: u64) -> u64 {
    mix64(element ^ mix64(index))
}

fn row_sum(a: &[u64], bt: &[u64], n: usize, i: usize, flip: Option<Flip>) -> u64 {
    let a_row = &a[i * n..(i + 1) * n];
    let mut sum = 0u64;
    for j in 0..n {
        let index = (i * n + j) as u64;
        let mut e = element(a_row, &bt[j * n..(j + 1) * n]);
        if let Some(f) = flip.filter(|f| f.element == index) {
            e ^= f.mask;
        }
        sum = sum.wrapping_add(contribution(e, index));
    }
    sum
}

/// One round on the CPU: the n row sums, as `Device::matmul` returns them.
pub fn rows(n: u32, seed: u64, flip: Option<Flip>, threads: usize) -> Vec<u64> {
    let (a, bt) = inputs(n, seed);
    let n = n as usize;
    let mut out = vec![0u64; n];
    let per_thread = n.div_ceil(threads.max(1)).max(1);
    let (a, bt) = (&a, &bt);
    std::thread::scope(|s| {
        for (t, chunk) in out.chunks_mut(per_thread).enumerate() {
            s.spawn(move || {
                for (k, sum) in chunk.iter_mut().enumerate() {
                    *sum = row_sum(a, bt, n, t * per_thread + k, flip);
                }
            });
        }
    });
    out
}

/// The seed of round `round` of a cycle.
pub fn round_seed(seed: u64, round: u64) -> u64 {
    stream(seed, round)
}

/// Folds a round's row sums, in row order, into one word.
pub fn fold_rows(rows: &[u64]) -> u64 {
    rows.iter()
        .fold(rows.len() as u64, |h, r| mix64(h ^ *r).rotate_left(23))
}

/// A cycle's running digest.
#[derive(Clone, Copy, Debug)]
pub struct Cycle(u64);

impl Cycle {
    pub fn new(seed: u64) -> Self {
        Cycle(mix64(seed))
    }

    pub fn add_round(&mut self, rows: &[u64]) {
        self.0 = mix64(self.0 ^ fold_rows(rows));
    }

    pub fn digest(self) -> u64 {
        self.0
    }
}

/// One whole cycle on a device, with no early stop.
pub fn device_cycle<D: Device>(
    device: &mut D,
    n: u32,
    rounds: u64,
    seed: u64,
) -> Result<u64, String> {
    let mut cycle = Cycle::new(seed);
    for round in 0..rounds {
        cycle.add_round(&device.matmul(n, round_seed(seed, round), None)?);
    }
    Ok(cycle.digest())
}

/// One whole cycle on the CPU.
pub fn reference_cycle(n: u32, rounds: u64, seed: u64, threads: usize) -> u64 {
    let mut cycle = Cycle::new(seed);
    for round in 0..rounds {
        cycle.add_round(&rows(n, round_seed(seed, round), None, threads));
    }
    cycle.digest()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn known_answer_short() {
        assert_eq!(
            reference_cycle(SHORT_N, SHORT_ROUNDS, DEFAULT_SEED, 4),
            known_answer(DEFAULT_SEED, SHORT_N, SHORT_ROUNDS).unwrap(),
        );
    }

    /// Minutes of CPU time each (about 1.5 and 6 on a 2024 core, divided
    /// by the cores): run with `make rs-test-known-answers`.
    #[test]
    #[ignore]
    fn known_answer_default_and_soak() {
        let threads = std::thread::available_parallelism().map_or(1, |n| n.get());
        for (n, rounds) in [(DEFAULT_N, DEFAULT_ROUNDS), (SOAK_N, SOAK_ROUNDS)] {
            assert_eq!(
                reference_cycle(n, rounds, DEFAULT_SEED, threads),
                known_answer(DEFAULT_SEED, n, rounds).unwrap(),
                "{n} x {rounds}"
            );
        }
    }

    #[test]
    fn float_inputs_are_exact_and_in_range() {
        for x in [
            0u64,
            1 << 11,
            u64::MAX,
            0x8000_0000_0000_0000,
            0x1234_5678_9ABC_DEF0,
        ] {
            let d = (x >> 11) as f64 * TWO_POW_MINUS_53 - 0.5;
            assert!((-0.5..0.5).contains(&d));
            // Undoing the scaling gives back the integer: nothing was rounded.
            assert_eq!(((d + 0.5) * (1u64 << 53) as f64) as u64, x >> 11);
            let f = (x >> 40) as f32 * TWO_POW_MINUS_24 - 0.5;
            assert!((-0.5..0.5).contains(&f));
            assert_eq!(((f + 0.5) * (1u32 << 24) as f32) as u64, x >> 40);
        }
    }

    #[test]
    fn the_thread_count_does_not_change_a_round() {
        let one = rows(24, 9, None, 1);
        assert_eq!(one.len(), 24);
        assert_eq!(rows(24, 9, None, 5), one);
        assert_eq!(rows(24, 9, None, 64), one);
        assert_ne!(rows(24, 10, None, 1), one);
    }

    #[test]
    fn a_flipped_bit_changes_one_row_and_the_digest() {
        let clean = rows(16, 3, None, 2);
        let flip = Flip {
            element: 16 * 5 + 2,
            mask: 1 << 40,
        };
        let bad = rows(16, 3, Some(flip), 2);
        let differing: Vec<usize> = (0..16).filter(|i| clean[*i] != bad[*i]).collect();
        assert_eq!(differing, [5]);
        assert_ne!(fold_rows(&clean), fold_rows(&bad));
    }

    #[test]
    fn the_digest_depends_on_seed_rounds_and_row_order() {
        let d = reference_cycle(8, 3, 1, 2);
        assert_eq!(d, reference_cycle(8, 3, 1, 1));
        assert_ne!(d, reference_cycle(8, 3, 2, 2));
        assert_ne!(d, reference_cycle(8, 4, 1, 2));
        assert_ne!(fold_rows(&[1, 2, 3]), fold_rows(&[3, 2, 1]));
    }
}
