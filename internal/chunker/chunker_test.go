package chunker_test

import (
	"bytes"
	"io"
	"math/rand"
	"testing"

	"github.com/matryer/is"
	"github.com/matthewmueller/chunky/internal/chunker"
)

func TestChunker(t *testing.T) {
	is := is.New(t)
	rng := rand.New(rand.NewSource(23))
	data := make([]byte, 8*1024*1024)
	_, err := rng.Read(data)
	is.NoErr(err)

	c := chunker.New(bytes.NewReader(data), chunker.DefaultMinSize, chunker.DefaultMaxSize)
	buf := make([]byte, chunker.DefaultMaxSize)

	offset := uint(0)
	count := 0
	for {
		chunk, err := c.Next(buf)
		if err == io.EOF {
			break
		}
		is.NoErr(err)
		count++
		expect := data[offset : offset+chunk.Length]
		is.Equal(len(chunk.Data), len(expect))
		if !bytes.Equal(chunk.Data, expect) {
			t.Fatalf("chunker mismatch at offset %d", offset)
		}
		offset += chunk.Length
	}

	is.True(count > 1)
	is.Equal(int(offset), len(data))
}
