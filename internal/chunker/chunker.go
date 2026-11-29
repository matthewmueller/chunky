package chunker

import (
	"io"

	"github.com/restic/chunker"
)

var pol = chunker.Pol(0x3DA3358B4DC173)

// DefaultMinSize and DefaultMaxSize bound FastCDC chunks for files larger than
// DefaultMaxSize, keeping per-object memory low and enabling chunk dedup.
const (
	DefaultMinSize uint = 64 * 1024
	DefaultMaxSize uint = 512 * 1024
)

// New returns a content-defined chunker over r with the given min/max chunk bounds.
func New(r io.Reader, minSize, maxSize uint) *Chunker {
	return &Chunker{
		ch: chunker.New(r, pol, chunker.WithBoundaries(minSize, maxSize)),
	}
}

type Chunk = chunker.Chunk

// Chunker wraps restic/chunker so callers can pass a reusable scratch buffer.
type Chunker struct {
	ch *chunker.Chunker
}

// Next reads the next chunk into buf, which must be at least maxSize bytes.
func (c *Chunker) Next(buf []byte) (Chunk, error) {
	return c.ch.Next(buf)
}
