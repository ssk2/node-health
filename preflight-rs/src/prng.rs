//! Small deterministic generators and hashes. Hand-written so that the
//! known-answer digests depend on nothing outside this crate.

const GOLDEN: u64 = 0x9E37_79B9_7F4A_7C15;

/// The SplitMix64 finaliser: a bijective mix of 64 bits.
#[inline]
pub fn mix64(mut z: u64) -> u64 {
    z = (z ^ (z >> 30)).wrapping_mul(0xBF58_476D_1CE4_E5B9);
    z = (z ^ (z >> 27)).wrapping_mul(0x94D0_49BB_1331_11EB);
    z ^ (z >> 31)
}

/// The value at `index` of the random stream for `seed`. Stateless, so
/// threads can write and verify any part of a buffer independently.
#[inline]
pub fn stream(seed: u64, index: u64) -> u64 {
    mix64(seed ^ index.wrapping_add(1).wrapping_mul(GOLDEN))
}

/// SplitMix64.
#[derive(Clone, Debug)]
pub struct SplitMix64(u64);

impl SplitMix64 {
    pub fn new(seed: u64) -> Self {
        SplitMix64(seed)
    }

    #[inline]
    pub fn next_u64(&mut self) -> u64 {
        self.0 = self.0.wrapping_add(GOLDEN);
        mix64(self.0)
    }
}

/// FNV-1a over 64-bit words instead of bytes: a cheap checksum for reports.
/// It is not what detects a miscompare (that is a byte-for-byte compare).
#[derive(Clone, Copy, Debug)]
pub struct Checksum(u64);

impl Default for Checksum {
    fn default() -> Self {
        Checksum(0xCBF2_9CE4_8422_2325)
    }
}

impl Checksum {
    /// Folds in a block 8 bytes at a time; a shorter tail goes in byte by
    /// byte.
    pub fn update(&mut self, bytes: &[u8]) {
        let (words, tail) = bytes.as_chunks::<8>();
        for w in words {
            self.0 = (self.0 ^ u64::from_le_bytes(*w)).wrapping_mul(0x0000_0100_0000_01B3);
        }
        for b in tail {
            self.0 = (self.0 ^ u64::from(*b)).wrapping_mul(0x0000_0100_0000_01B3);
        }
    }

    pub fn value(self) -> u64 {
        self.0
    }
}

pub fn hex(v: u64) -> String {
    format!("{v:016x}")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn splitmix_matches_reference_vector() {
        // Reference output of SplitMix64 for seed 0.
        let mut r = SplitMix64::new(0);
        assert_eq!(r.next_u64(), 0xE220_A839_7B1D_CDAF);
        assert_eq!(r.next_u64(), 0x6E78_9E6A_A1B9_65F4);
        assert_eq!(r.next_u64(), 0x06C4_5D18_8009_454F);
    }

    #[test]
    fn stream_depends_on_seed_and_index() {
        assert_ne!(stream(1, 0), stream(1, 1));
        assert_ne!(stream(1, 0), stream(2, 0));
        assert_eq!(stream(7, 9), stream(7, 9));
    }

    #[test]
    fn checksum_sees_a_single_bit() {
        let mut a = vec![0u8; 4099];
        let mut x = Checksum::default();
        x.update(&a);
        a[4098] ^= 0x10;
        let mut y = Checksum::default();
        y.update(&a);
        assert_ne!(x.value(), y.value());
    }
}
