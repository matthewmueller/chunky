package objects

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"path"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const (
	// CodecRaw stores uncompressed object bytes.
	CodecRaw byte = 0
	// CodecZstd stores zstd-compressed object bytes.
	CodecZstd byte = 1
	// MaxSize is the upper bound on a single raw object or chunk (16 MiB).
	MaxSize = 16 * 1024 * 1024
)

var (
	bufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 64*1024)
			return &b
		},
	}
	encPool = sync.Pool{
		New: func() any {
			enc, err := zstd.NewWriter(nil,
				zstd.WithEncoderConcurrency(1),
				zstd.WithLowerEncoderMem(true),
				zstd.WithWindowSize(512*1024),
			)
			if err != nil {
				panic(err)
			}
			return enc
		},
	}
	decPool = sync.Pool{
		New: func() any {
			dec, err := zstd.NewReader(nil,
				zstd.WithDecoderConcurrency(1),
				zstd.WithDecoderLowmem(true),
			)
			if err != nil {
				panic(err)
			}
			return dec
		},
	}
)

// ValidHash reports whether h is a 64-character lowercase hex SHA-256 digest.
func ValidHash(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := range len(h) {
		c := h[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// Path returns the sharded repository path for a content hash.
func Path(h string) string {
	return path.Join("objects", h[:2], h[2:])
}

// Hash returns the lowercase hex SHA-256 digest of raw.
func Hash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Encode prefixes raw with a 1-byte codec flag, compressing with zstd only
// when it actually shrinks the payload.
func Encode(raw []byte) []byte {
	enc := encPool.Get().(*zstd.Encoder)
	// Pre-allocate with the codec byte at index 0
	dst := make([]byte, 1, len(raw)+1)
	dst[0] = CodecZstd
	compressed := enc.EncodeAll(raw, dst)
	encPool.Put(enc)

	if len(compressed) < len(raw)+1 {
		return compressed
	}
	out := make([]byte, 1+len(raw))
	out[0] = CodecRaw
	copy(out[1:], raw)
	return out
}

// Verify checks that an encoded object decodes cleanly and matches expectedHash.
func Verify(encoded []byte, expectedHash string) error {
	if !ValidHash(expectedHash) {
		return fmt.Errorf("objects: invalid hash %q", expectedHash)
	}
	if len(encoded) == 0 {
		return fmt.Errorf("objects: empty payload for %s", expectedHash)
	}
	var raw []byte
	switch encoded[0] {
	case CodecRaw:
		raw = encoded[1:]
	case CodecZstd:
		dec := decPool.Get().(*zstd.Decoder)
		var err error
		raw, err = dec.DecodeAll(encoded[1:], nil)
		decPool.Put(dec)
		if err != nil {
			return fmt.Errorf("objects: unable to decompress %s: %w", expectedHash, err)
		}
	default:
		return fmt.Errorf("objects: unknown codec %d for %s", encoded[0], expectedHash)
	}
	if len(raw) > MaxSize {
		return fmt.Errorf("objects: object %s exceeds max size (%d > %d)", expectedHash, len(raw), MaxSize)
	}
	if got := Hash(raw); got != expectedHash {
		return fmt.Errorf("objects: hash mismatch: expected %s, got %s", expectedHash, got)
	}
	return nil
}

// Copy streams an encoded object from r to w, verifying its SHA-256 digest
// against expectedHash (when non-empty) and optionally feeding wholeHash.
func Copy(w io.Writer, r io.Reader, expectedHash string, wholeHash hash.Hash) error {
	var header [1]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return fmt.Errorf("objects: unable to read codec header: %w", err)
	}

	var src io.Reader
	switch header[0] {
	case CodecRaw:
		src = r
	case CodecZstd:
		dec := decPool.Get().(*zstd.Decoder)
		if err := dec.Reset(r); err != nil {
			decPool.Put(dec)
			return fmt.Errorf("objects: unable to reset zstd decoder: %w", err)
		}
		defer func() {
			dec.Reset(nil)
			decPool.Put(dec)
		}()
		src = dec
	default:
		return fmt.Errorf("objects: unknown codec %d", header[0])
	}

	var objHash hash.Hash
	dst := w
	if expectedHash != "" {
		objHash = sha256.New()
		if wholeHash != nil {
			dst = io.MultiWriter(w, objHash, wholeHash)
		} else {
			dst = io.MultiWriter(w, objHash)
		}
	} else if wholeHash != nil {
		dst = io.MultiWriter(w, wholeHash)
	}

	bp := bufPool.Get().(*[]byte)
	_, err := io.CopyBuffer(dst, src, *bp)
	bufPool.Put(bp)
	if err != nil {
		return fmt.Errorf("objects: unable to stream object: %w", err)
	}

	if objHash != nil {
		if got := hex.EncodeToString(objHash.Sum(nil)); got != expectedHash {
			return fmt.Errorf("objects: hash mismatch: expected %s, got %s", expectedHash, got)
		}
	}
	return nil
}
