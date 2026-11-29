package local_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/matryer/is"
	"github.com/matthewmueller/chunky/repos"
	"github.com/matthewmueller/chunky/repos/local"
)

func TestAtomicWrite(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	dir := t.TempDir()
	repo, err := local.Open(dir)
	is.NoErr(err)
	defer repo.Close()

	is.NoErr(repo.Write(ctx, "objects/ab/cdef", strings.NewReader("hello")))
	data, err := repos.ReadFile(ctx, repo, "objects/ab/cdef")
	is.NoErr(err)
	is.Equal(string(data), "hello")

	// Overwriting atomically replaces content
	is.NoErr(repo.Write(ctx, "tags/latest", strings.NewReader("v1")))
	is.NoErr(repo.Write(ctx, "tags/latest", strings.NewReader("v2")))
	data, err = repos.ReadFile(ctx, repo, "tags/latest")
	is.NoErr(err)
	is.Equal(string(data), "v2")

	// A write that fails partway leaves existing files intact and leaves no partial file
	oops := errors.New("oops")
	err = repo.Write(ctx, "tags/latest", io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(oops)))
	is.True(errors.Is(err, oops))
	data, err = repos.ReadFile(ctx, repo, "tags/latest")
	is.NoErr(err)
	is.Equal(string(data), "v2")

	err = repo.Write(ctx, "objects/ab/broken", io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(oops)))
	is.True(errors.Is(err, oops))
	_, err = repo.Stat(ctx, "objects/ab/broken")
	is.True(errors.Is(err, fs.ErrNotExist))

	// Staging directory has no leftover temp files
	des, err := repo.ReadDir(ctx, "tmp")
	is.NoErr(err)
	is.Equal(len(des), 0)
}

func TestRootConfinement(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	parent := t.TempDir()
	secretPath := filepath.Join(parent, "secret.txt")
	is.NoErr(os.WriteFile(secretPath, []byte("top-secret"), 0600))

	repoDir := filepath.Join(parent, "repo")
	repo, err := local.Open(repoDir)
	is.NoErr(err)
	defer repo.Close()

	// Path traversal is rejected
	_, err = repo.Open(ctx, "../secret.txt")
	is.True(err != nil)
	err = repo.Write(ctx, "../escape.txt", strings.NewReader("bad"))
	is.True(err != nil)
	err = repo.Remove(ctx, "../secret.txt")
	is.True(err != nil)

	// Symlink escaping the root is blocked by os.Root
	is.NoErr(os.Symlink(secretPath, filepath.Join(repoDir, "escape")))
	_, err = repo.Open(ctx, "escape")
	is.True(err != nil)
	_, err = repo.Stat(ctx, "escape")
	is.True(err != nil)
}

func TestRemoveMissing(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	repo, err := local.Open(t.TempDir())
	is.NoErr(err)
	defer repo.Close()

	is.NoErr(repo.Write(ctx, "tags/v1", strings.NewReader("a")))
	is.NoErr(repo.Remove(ctx, "tags/v1"))
	_, err = repo.Stat(ctx, "tags/v1")
	is.True(errors.Is(err, fs.ErrNotExist))

	// Removing a missing file is not an error
	is.NoErr(repo.Remove(ctx, "tags/v1"))
}
