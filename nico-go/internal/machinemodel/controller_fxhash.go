package machinemodel

import (
	"encoding/binary"
	"math/bits"
)

// FxHasher is rustc_hash::FxHasher (rustc-hash 2.1.2, the version in Core's
// Cargo.lock) on a 64-bit target, with the std::hash::Hasher default methods
// Core's health history hash reaches: write, write_u8, write_usize and the
// stable `write_str` (the bytes followed by 0xff).
//
// Core stores `format!("{:#x}", hasher.finish())` of
// HealthReport::hash_without_timestamps in machine_health_history.health_hash
// and skips the insert when the newest stored hash is equal, so the value
// must be the one Core computes.
type FxHasher struct{ hash uint64 }

const (
	fxK                         uint64 = 0xf1357aea2e62a9c5
	fxSeed1                     uint64 = 0x243f6a8885a308d3
	fxSeed2                     uint64 = 0x13198a2e03707344
	fxPreventTrivialZeroCollaps uint64 = 0xa4093822299f31d0
)

func (h *FxHasher) addToHash(i uint64) { h.hash = (h.hash + i) * fxK }

// WriteUsize is Hasher::write_usize.
func (h *FxHasher) WriteUsize(i uint64) { h.addToHash(i) }

// WriteU8 is Hasher::write_u8.
func (h *FxHasher) WriteU8(i uint8) { h.addToHash(uint64(i)) }

// Write is Hasher::write: the byte string is compressed to one u64.
func (h *FxHasher) Write(b []byte) { h.addToHash(fxHashBytes(b)) }

// WriteStr is the stable default Hasher::write_str, which `impl Hash for
// str` calls: write(bytes) then write_u8(0xff).
func (h *FxHasher) WriteStr(s string) {
	h.Write([]byte(s))
	h.WriteU8(0xff)
}

// WriteOptionStr is `impl Hash for Option<String>`: the discriminant as an
// isize (0 for None, 1 for Some), then the string.
func (h *FxHasher) WriteOptionStr(s *string) {
	if s == nil {
		h.WriteUsize(0)
		return
	}
	h.WriteUsize(1)
	h.WriteStr(*s)
}

// Finish is Hasher::finish.
func (h *FxHasher) Finish() uint64 { return bits.RotateLeft64(h.hash, 26) }

func fxMultiplyMix(x, y uint64) uint64 {
	hi, lo := bits.Mul64(x, y)
	return lo ^ hi
}

func fxHashBytes(b []byte) uint64 {
	n := len(b)
	s0, s1 := fxSeed1, fxSeed2
	le := binary.LittleEndian
	switch {
	case n > 16:
		// The bulk can partially overlap with the suffix.
		for bulk := b[:n-1]; len(bulk) >= 16; bulk = bulk[16:] {
			x, y := le.Uint64(bulk[:8]), le.Uint64(bulk[8:16])
			t := fxMultiplyMix(s0^x, fxPreventTrivialZeroCollaps^y)
			s0, s1 = s1, t
		}
		suffix := b[n-16:]
		s0 ^= le.Uint64(suffix[:8])
		s1 ^= le.Uint64(suffix[8:])
	case n >= 8:
		s0 ^= le.Uint64(b[:8])
		s1 ^= le.Uint64(b[n-8:])
	case n >= 4:
		s0 ^= uint64(le.Uint32(b[:4]))
		s1 ^= uint64(le.Uint32(b[n-4:]))
	case n > 0:
		lo, mid, hi := b[0], b[n/2], b[n-1]
		s0 ^= uint64(lo)
		s1 ^= uint64(hi)<<8 | uint64(mid)
	}
	return fxMultiplyMix(s0, s1) ^ uint64(n)
}
