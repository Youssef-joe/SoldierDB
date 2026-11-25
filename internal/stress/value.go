package stress

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"hash/fnv"
)

// Self-validating values let any reader detect a torn, mixed-up or corrupt
// value without knowing what the writer intended. Layout:
//
//	| magic "SV" (2) | version (8) | key length (2) | key | pad length (2) | pad | crc32 (4) |
//
// The checksum covers everything before it, the embedded key must equal the
// key the value was read under, and the version lets readers check that what
// they see of one key never goes back in time.
const (
	valueMagic0 = 'S'
	valueMagic1 = 'V'
	valueFixed  = 2 + 8 + 2 + 2 + 4
)

// ErrCorruptValue is wrapped by every DecodeValue failure.
var ErrCorruptValue = errors.New("corrupt value")

// EncodeValue builds a self-validating value for key at version. The padding
// length and bytes are derived from key and version, so the same pair always
// produces the same bytes and an exact comparison against a model is possible.
func EncodeValue(key []byte, version uint64, maxPadding int) []byte {
	seed := mixKey(key, version)
	padding := 0
	if maxPadding > 0 {
		padding = int(seed % uint64(maxPadding+1))
	}
	value := make([]byte, 0, valueFixed+len(key)+padding)
	value = append(value, valueMagic0, valueMagic1)
	value = binary.BigEndian.AppendUint64(value, version)
	value = binary.BigEndian.AppendUint16(value, uint16(len(key)))
	value = append(value, key...)
	value = binary.BigEndian.AppendUint16(value, uint16(padding))
	value = appendPattern(value, seed, padding)
	return binary.BigEndian.AppendUint32(value, crc32.ChecksumIEEE(value))
}

// DecodeValue checks a value read under key and returns its version.
func DecodeValue(key, value []byte) (uint64, error) {
	if len(value) < valueFixed {
		return 0, fmt.Errorf("%w: %d bytes is shorter than the %d-byte minimum", ErrCorruptValue, len(value), valueFixed)
	}
	body := value[:len(value)-4]
	want := binary.BigEndian.Uint32(value[len(value)-4:])
	if got := crc32.ChecksumIEEE(body); got != want {
		return 0, fmt.Errorf("%w: checksum %08x, stored %08x", ErrCorruptValue, got, want)
	}
	if body[0] != valueMagic0 || body[1] != valueMagic1 {
		return 0, fmt.Errorf("%w: bad magic %q", ErrCorruptValue, body[:2])
	}
	version := binary.BigEndian.Uint64(body[2:10])
	keyLength := int(binary.BigEndian.Uint16(body[10:12]))
	if 12+keyLength+2 > len(body) {
		return 0, fmt.Errorf("%w: key length %d overruns the value", ErrCorruptValue, keyLength)
	}
	embedded := body[12 : 12+keyLength]
	if string(embedded) != string(key) {
		return 0, fmt.Errorf("%w: value belongs to key %q, read under %q", ErrCorruptValue, embedded, key)
	}
	paddingLength := int(binary.BigEndian.Uint16(body[12+keyLength:]))
	if 12+keyLength+2+paddingLength != len(body) {
		return 0, fmt.Errorf("%w: padding length %d does not match the value size", ErrCorruptValue, paddingLength)
	}
	return version, nil
}

// PatternValue builds a value of exactly size bytes whose content is derived
// from key and size. Unlike EncodeValue it has no header, so it works for any
// size including zero; CheckPattern detects a value that belongs to another
// key or was damaged.
func PatternValue(key []byte, size int) []byte {
	return appendPattern(make([]byte, 0, size), mixKey(key, uint64(size)), size)
}

// CheckPattern reports whether value is the pattern for key at its length.
func CheckPattern(key, value []byte) bool {
	seed := mixKey(key, uint64(len(value)))
	state := seed | 1
	for index := range value {
		state = xorshift(state)
		if value[index] != byte(state) {
			return false
		}
	}
	return true
}

func appendPattern(dst []byte, seed uint64, size int) []byte {
	state := seed | 1
	for range size {
		state = xorshift(state)
		dst = append(dst, byte(state))
	}
	return dst
}

func mixKey(key []byte, salt uint64) uint64 {
	hasher := fnv.New64a()
	hasher.Write(key)
	return splitmix(hasher.Sum64() ^ splitmix(salt))
}

func splitmix(value uint64) uint64 {
	value += 0x9E3779B97F4A7C15
	value = (value ^ (value >> 30)) * 0xBF58476D1CE4E5B9
	value = (value ^ (value >> 27)) * 0x94D049BB133111EB
	return value ^ (value >> 31)
}

func xorshift(state uint64) uint64 {
	state ^= state << 13
	state ^= state >> 7
	state ^= state << 17
	return state
}
