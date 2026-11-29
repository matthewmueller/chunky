package repos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/matthewmueller/virt"
)

type Tree = virt.Tree
type File = virt.File
type ReadFS = virt.FromFS
type FS = virt.FS

// FormatVersion is the on-disk format version written to the repo's format file.
const FormatVersion = "2"

// ErrUnsupportedFormat is returned when opening or writing to a repository
// created by an incompatible chunky version (e.g. a legacy packs/ repo).
var ErrUnsupportedFormat = errors.New("repos: unsupported repository format")

// Parse parses a repository path and returns a URL.
func Parse(repoPath string) (*url.URL, error) {
	// Handle SSH-like paths
	if !strings.Contains(repoPath, "://") && strings.Contains(repoPath, "@") {
		repoPath = "ssh://" + repoPath
	}

	// Handle connection strings
	if strings.Contains(repoPath, "://") {
		u, err := url.Parse(repoPath)
		if err != nil {
			return u, err
		}
		if u.Scheme == "" {
			return nil, fmt.Errorf("unsupported repository %q. Relative path is not allowed as a repository path", repoPath)
		}
		return u, nil
	}

	// Fallback to local file paths
	return &url.URL{
		Scheme: "file",
		Path:   filepath.Clean(repoPath),
	}, nil
}

// Repo is a streaming, path-keyed repository storage backend.
// Implementations must handle atomic whole-file writes and parent directory
// creation in Write, and treat removing a missing path as a no-op.
type Repo interface {
	Open(ctx context.Context, path string) (io.ReadCloser, error)
	Write(ctx context.Context, path string, r io.Reader) error
	Stat(ctx context.Context, path string) (fs.FileInfo, error)
	ReadDir(ctx context.Context, dir string) ([]fs.DirEntry, error)
	Remove(ctx context.Context, path string) error
	Close() error
}

// Pusher is an optional fast path implemented by server-backed repos (like
// repos/http) so uploads negotiate missing objects in one request and stream
// all missing objects plus the commit in a single request.
type Pusher interface {
	Plan(ctx context.Context, hashes []string) (missing []string, err error)
	Push(ctx context.Context, body io.Reader) (commitId string, err error)
}

// ReadFile reads an entire file from the repository.
func ReadFile(ctx context.Context, repo Repo, fpath string) ([]byte, error) {
	rc, err := repo.Open(ctx, fpath)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

// WriteFile writes data to a file in the repository atomically.
func WriteFile(ctx context.Context, repo Repo, fpath string, data []byte) error {
	return repo.Write(ctx, fpath, bytes.NewReader(data))
}

// CheckFormat verifies that repo is either empty/uninitialized or uses the
// current FormatVersion. Legacy v0.8 repos (packs/ without format) return
// ErrUnsupportedFormat.
func CheckFormat(ctx context.Context, repo Repo) error {
	data, err := ReadFile(ctx, repo, "format")
	if nil == err {
		ver := strings.TrimSpace(string(data))
		if ver != FormatVersion {
			return fmt.Errorf("%w: got %q, want %q", ErrUnsupportedFormat, ver, FormatVersion)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, legacy := range []string{"packs", "commits"} {
		if _, err := repo.Stat(ctx, legacy); nil == err {
			return fmt.Errorf("%w: legacy %s repository found", ErrUnsupportedFormat, legacy)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Create writes the format marker if it isn't already present, after verifying
// the repo isn't an incompatible format.
func Create(ctx context.Context, repo Repo) error {
	if err := CheckFormat(ctx, repo); err != nil {
		return err
	}
	if _, err := repo.Stat(ctx, "format"); nil == err {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return WriteFile(ctx, repo, "format", []byte(FormatVersion+"\n"))
}
