package repos

import (
	"context"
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

// Parse parses a repository path and returns a URL.
func Parse(repoPath string) (*url.URL, error) {
	// Handle SSH-like paths
	if !strings.Contains(repoPath, "://") && strings.Contains(repoPath, "@") {
		repoPath = "ssh://" + repoPath
	}

	// Handle connection strings
	if strings.Contains(repoPath, "://") {
		url, err := url.Parse(repoPath)
		if err != nil {
			return url, err
		}
		if url.Scheme == "" {
			return nil, fmt.Errorf("unsupported repository %q. Relative path is not allowed as a repository path", repoPath)
		}
		return url, nil
	}

	// Fallback to local file paths
	return &url.URL{
		Scheme: "file",
		Path:   filepath.Clean(repoPath),
	}, nil
}

// Repo is a repository interface for uploading and downloading files
type Repo interface {
	// Upload from a filesystem to the repository
	Upload(ctx context.Context, file *File) error
	// Download paths from the repository to a filesystem
	Download(ctx context.Context, path string) (*File, error)
	// ReadDir reads a directory from the repository
	ReadDir(dir string) ([]fs.DirEntry, error)
	// RemoveAll removes a path and anything it contains, like os.RemoveAll. A
	// missing path is not an error.
	RemoveAll(path string) error
	// Close the repository
	Close() error
}

// Creator is a Repo that can also create a file as it's read, without holding
// it in memory
type Creator interface {
	// Create a file from a reader. It's an fs.ErrExist error if the file
	// exists, and a file that fails partway isn't left behind.
	Create(ctx context.Context, path string, mode fs.FileMode, from io.Reader) error
}

// Download a single file from the repository.
func Download(ctx context.Context, repo Repo, path string) (*File, error) {
	return repo.Download(ctx, path)
}
