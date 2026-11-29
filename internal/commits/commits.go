package commits

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/matthewmueller/chunky/internal/tags"
	"github.com/matthewmueller/chunky/internal/timeid"
	"github.com/matthewmueller/chunky/repos"
	"github.com/segmentio/ksuid"
)

func New(user string, createdAt time.Time) *Commit {
	return &Commit{
		id:        ksuid.New().String(),
		user:      user,
		createdAt: createdAt,
		byPath:    map[string]int{},
	}
}

type Commit struct {
	id        string
	user      string
	createdAt time.Time
	size      uint64
	files     []*File
	byPath    map[string]int
}

// File is one entry in a commit manifest. It references content-addressed
// objects by hash only, never by physical storage location.
type File struct {
	Path    string      `json:"path"`
	Mode    fs.FileMode `json:"mode"`
	Size    int64       `json:"size,omitempty"`
	ModTime int64       `json:"modtime,omitempty"`
	// Hash is the sha256 hex digest of the raw file bytes. Empty for symlinks
	// and zero-byte regular files.
	Hash string `json:"hash,omitempty"`
	// Chunks lists the ordered chunk hashes for files larger than MaxChunkSize.
	// Omitted when the file is stored as a single object at Hash.
	Chunks []string `json:"chunks,omitempty"`
	// Link holds the target path for symlinks (stored inline, no object needed).
	Link string `json:"link,omitempty"`
}

// ObjectHashes returns the object hashes required to reconstruct this file.
func (f *File) ObjectHashes() []string {
	if len(f.Chunks) > 0 {
		return f.Chunks
	}
	if f.Hash != "" {
		return []string{f.Hash}
	}
	return nil
}

func (c *Commit) Files() []*File {
	return c.files
}

func (c *Commit) ID() string {
	if c.id != "" {
		return c.id
	}
	return timeid.Encode(c.createdAt)
}

func (c *Commit) CreatedAt() time.Time {
	return c.createdAt
}

func (c *Commit) Size() uint64 {
	return c.size
}

func (c *Commit) User() string {
	return c.user
}

func (c *Commit) Add(file *File) {
	if c.byPath == nil {
		c.byPath = make(map[string]int, len(c.files))
		for i, f := range c.files {
			c.byPath[f.Path] = i
		}
	}
	if _, exists := c.byPath[file.Path]; exists {
		return
	}
	c.byPath[file.Path] = len(c.files)
	c.files = append(c.files, file)
	if file.Size > 0 {
		c.size += uint64(file.Size)
	}
}

func (c *Commit) File(fpath string) (*File, bool) {
	if c.byPath != nil {
		if idx, ok := c.byPath[fpath]; ok {
			return c.files[idx], true
		}
		return nil, false
	}
	for _, f := range c.files {
		if f.Path == fpath {
			return f, true
		}
	}
	return nil, false
}

type commitState struct {
	ID        string    `json:"id,omitempty"`
	User      string    `json:"user,omitempty"`
	CreatedAt time.Time `json:"created_at,omitempty"`
	Checksum  string    `json:"checksum,omitempty"`
	Size      uint64    `json:"size,omitempty"`
	Files     []*File   `json:"files,omitempty"`
}

func computeChecksum(files []*File) string {
	h := sha256.New()
	for _, f := range files {
		h.Write([]byte(f.Path))
		h.Write([]byte{0})
		h.Write([]byte(strconv.FormatUint(uint64(f.Mode), 8)))
		h.Write([]byte{0})
		h.Write([]byte(strconv.FormatInt(f.Size, 10)))
		h.Write([]byte{0})
		h.Write([]byte(f.Hash))
		h.Write([]byte{0})
		h.Write([]byte(f.Link))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (c *commitState) Verify() error {
	if c.Checksum != computeChecksum(c.Files) {
		return fmt.Errorf("commits: checksum mismatch")
	}
	return nil
}

func (c *Commit) state() *commitState {
	files := slices.Clone(c.files)
	slices.SortFunc(files, func(a, b *File) int {
		return strings.Compare(a.Path, b.Path)
	})
	return &commitState{
		ID:        c.id,
		User:      c.user,
		CreatedAt: c.createdAt,
		Checksum:  computeChecksum(files),
		Size:      c.size,
		Files:     files,
	}
}

func (c *Commit) Encode(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(c.state())
}

func (c *Commit) Pack() ([]byte, error) {
	raw, err := json.Marshal(c.state())
	if err != nil {
		return nil, fmt.Errorf("commits: unable to encode commit: %w", err)
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithLowerEncoderMem(true))
	if err != nil {
		return nil, err
	}
	defer enc.Close()
	return enc.EncodeAll(raw, nil), nil
}

func Unpack(data []byte) (*Commit, error) {
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
	if err != nil {
		return nil, fmt.Errorf("commits: unable to create zstd reader: %w", err)
	}
	defer dec.Close()
	raw, err := dec.DecodeAll(data, nil)
	if err != nil {
		return nil, fmt.Errorf("commits: unable to decompress commit: %w", err)
	}
	var state commitState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, fmt.Errorf("commits: unable to decode commit: %w", err)
	}
	if err := state.Verify(); err != nil {
		return nil, fmt.Errorf("commits: error verifying commit: %w", err)
	}
	byPath := make(map[string]int, len(state.Files))
	for i, f := range state.Files {
		byPath[f.Path] = i
	}
	return &Commit{
		id:        state.ID,
		user:      state.User,
		createdAt: state.CreatedAt,
		size:      state.Size,
		files:     state.Files,
		byPath:    byPath,
	}, nil
}

func read(ctx context.Context, repo repos.Repo, fpath string) (*Commit, error) {
	data, err := repos.ReadFile(ctx, repo, fpath)
	if err != nil {
		return nil, err
	}
	return Unpack(data)
}

// Read reads a commit by its id or by a tag name.
func Read(ctx context.Context, repo repos.Repo, revision string) (*Commit, error) {
	if err := repos.CheckFormat(ctx, repo); err != nil {
		return nil, err
	}
	commit, err := read(ctx, repo, path.Join("commits", revision))
	if nil == err {
		return commit, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("commits: unable to read commit %q: %w", revision, err)
	}
	tag, err := tags.Read(ctx, repo, revision)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("commits: revision not found: %s: %w", revision, err)
		}
		return nil, fmt.Errorf("commits: unable to read tag %q: %w", revision, err)
	}
	commit, err = read(ctx, repo, path.Join("commits", tag.Newest()))
	if err != nil {
		return nil, fmt.Errorf("commits: unable to read commit %q for tag %q: %w", tag.Newest(), revision, err)
	}
	return commit, nil
}

// ReadAll reads all commits in the repository, newest first.
func ReadAll(ctx context.Context, repo repos.Repo) (list []*Commit, err error) {
	if err := repos.CheckFormat(ctx, repo); err != nil {
		return nil, err
	}
	des, err := repo.ReadDir(ctx, "commits")
	if err != nil {
		return nil, fmt.Errorf("commits: unable to read commits directory: %w", err)
	}
	for _, de := range des {
		if de.IsDir() {
			continue
		}
		fpath := path.Join("commits", de.Name())
		commit, err := read(ctx, repo, fpath)
		if err != nil {
			return nil, fmt.Errorf("commits: unable to read commit %q: %w", fpath, err)
		}
		list = append(list, commit)
	}
	slices.SortFunc(list, func(a, b *Commit) int {
		if a.createdAt.After(b.createdAt) {
			return -1
		}
		if a.createdAt.Before(b.createdAt) {
			return 1
		}
		return strings.Compare(b.id, a.id)
	})
	return list, nil
}
