package stream

import (
	"encoding/binary"
	"fmt"
	"io"
)

var magic = [5]byte{'C', 'H', 'K', 'Y', 1}

const (
	// KindObject carries an encoded content-addressed object keyed by its SHA-256 hex digest.
	KindObject byte = 1
	// KindCommit carries a packed commit manifest keyed by its commit ID.
	KindCommit byte = 2

	maxKeyLen = 256
)

// Frame is one item in a push stream.
type Frame struct {
	Kind    byte
	Key     string
	Payload []byte
}

// Writer encodes frames onto an io.Writer.
type Writer struct {
	w           io.Writer
	wroteHeader bool
	hdr         [7]byte
}

// NewWriter creates a framed stream writer.
func NewWriter(w io.Writer) *Writer {
	return &Writer{w: w}
}

// WriteFrame writes a single frame to the stream.
func (w *Writer) WriteFrame(kind byte, key string, payload []byte) error {
	if len(key) > maxKeyLen {
		return fmt.Errorf("stream: key too long (%d bytes)", len(key))
	}
	if !w.wroteHeader {
		if _, err := w.w.Write(magic[:]); err != nil {
			return fmt.Errorf("stream: unable to write header: %w", err)
		}
		w.wroteHeader = true
	}
	w.hdr[0] = kind
	binary.BigEndian.PutUint16(w.hdr[1:3], uint16(len(key)))
	binary.BigEndian.PutUint32(w.hdr[3:7], uint32(len(payload)))
	if _, err := w.w.Write(w.hdr[:]); err != nil {
		return fmt.Errorf("stream: unable to write frame header: %w", err)
	}
	if _, err := io.WriteString(w.w, key); err != nil {
		return fmt.Errorf("stream: unable to write frame key: %w", err)
	}
	if len(payload) > 0 {
		if _, err := w.w.Write(payload); err != nil {
			return fmt.Errorf("stream: unable to write frame payload: %w", err)
		}
	}
	return nil
}

// Reader decodes frames from an io.Reader.
type Reader struct {
	r   io.Reader
	hdr [7]byte
	key [maxKeyLen]byte
}

// NewReader verifies the stream magic header and returns a frame reader.
func NewReader(r io.Reader) (*Reader, error) {
	var got [5]byte
	if _, err := io.ReadFull(r, got[:]); err != nil {
		return nil, fmt.Errorf("stream: unable to read header: %w", err)
	}
	if got != magic {
		return nil, fmt.Errorf("stream: invalid header %q", got)
	}
	return &Reader{r: r}, nil
}

// Next reads the next frame, returning io.EOF at the end of the stream.
// Frames whose payload exceeds maxPayload are rejected before allocating.
func (r *Reader) Next(maxPayload int) (Frame, error) {
	_, err := io.ReadFull(r.r, r.hdr[:])
	if err != nil {
		if err == io.EOF {
			return Frame{}, io.EOF
		}
		return Frame{}, fmt.Errorf("stream: unable to read frame header: %w", err)
	}
	kind := r.hdr[0]
	keyLen := int(binary.BigEndian.Uint16(r.hdr[1:3]))
	if keyLen == 0 || keyLen > maxKeyLen {
		return Frame{}, fmt.Errorf("stream: invalid key length %d", keyLen)
	}
	payloadLen := int(binary.BigEndian.Uint32(r.hdr[3:7]))
	if payloadLen > maxPayload {
		return Frame{}, fmt.Errorf("stream: payload length %d exceeds max %d", payloadLen, maxPayload)
	}
	if _, err := io.ReadFull(r.r, r.key[:keyLen]); err != nil {
		return Frame{}, fmt.Errorf("stream: unable to read frame key: %w", err)
	}
	payload := make([]byte, payloadLen)
	if payloadLen > 0 {
		if _, err := io.ReadFull(r.r, payload); err != nil {
			return Frame{}, fmt.Errorf("stream: unable to read frame payload: %w", err)
		}
	}
	return Frame{
		Kind:    kind,
		Key:     string(r.key[:keyLen]),
		Payload: payload,
	}, nil
}
