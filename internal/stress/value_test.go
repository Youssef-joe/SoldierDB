package stress

import (
	"bytes"
	"errors"
	"testing"
)

func TestEncodeValueRoundTrip(t *testing.T) {
	key := []byte("w01/k000042")
	for _, version := range []uint64{0, 1, 77, 1 << 40} {
		value := EncodeValue(key, version, 200)
		got, err := DecodeValue(key, value)
		if err != nil {
			t.Fatalf("DecodeValue(version %d): %v", version, err)
		}
		if got != version {
			t.Fatalf("version = %d, want %d", got, version)
		}
		if !bytes.Equal(value, EncodeValue(key, version, 200)) {
			t.Fatalf("EncodeValue is not deterministic for version %d", version)
		}
	}
}

func TestDecodeValueDetectsEveryFlippedByte(t *testing.T) {
	key := []byte("account/0007")
	value := EncodeValue(key, 9, 64)
	for index := range value {
		damaged := append([]byte(nil), value...)
		damaged[index] ^= 0x40
		if _, err := DecodeValue(key, damaged); !errors.Is(err, ErrCorruptValue) {
			t.Fatalf("flipping byte %d went unnoticed (err = %v)", index, err)
		}
	}
}

func TestDecodeValueDetectsTruncationAndWrongKey(t *testing.T) {
	key := []byte("w00/k000001")
	value := EncodeValue(key, 3, 32)
	for length := 0; length < len(value); length++ {
		if _, err := DecodeValue(key, value[:length]); !errors.Is(err, ErrCorruptValue) {
			t.Fatalf("truncation to %d bytes went unnoticed", length)
		}
	}
	if _, err := DecodeValue([]byte("w00/k000002"), value); !errors.Is(err, ErrCorruptValue) {
		t.Fatalf("value read under another key went unnoticed (err = %v)", err)
	}
}

func TestPatternValueDetectsCorruptionAndSwaps(t *testing.T) {
	key := []byte("some-key")
	for _, size := range []int{0, 1, 17, 3000} {
		value := PatternValue(key, size)
		if len(value) != size {
			t.Fatalf("PatternValue size = %d, want %d", len(value), size)
		}
		if !CheckPattern(key, value) {
			t.Fatalf("fresh pattern of size %d does not check", size)
		}
		if size == 0 {
			continue
		}
		damaged := append([]byte(nil), value...)
		damaged[size/2] ^= 1
		if CheckPattern(key, damaged) {
			t.Fatalf("damaged pattern of size %d went unnoticed", size)
		}
		if CheckPattern([]byte("other-key"), value) {
			t.Fatalf("pattern of size %d accepted under another key", size)
		}
	}
}
