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
	"github.com/matthewmueller/chunky/repos/local"
	"github.com/matthewmueller/virt"
)

func TestCreate(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	dir := t.TempDir()
	repo := local.New(virt.OS(dir))

	is.NoErr(repo.Create(ctx, "packs/a", 0644, strings.NewReader("a")))
	data, err := os.ReadFile(filepath.Join(dir, "packs", "a"))
	is.NoErr(err)
	is.Equal(string(data), "a")

	// A file that exists is left as it was
	err = repo.Create(ctx, "packs/a", 0644, strings.NewReader("a2"))
	is.True(errors.Is(err, fs.ErrExist))
	data, err = os.ReadFile(filepath.Join(dir, "packs", "a"))
	is.NoErr(err)
	is.Equal(string(data), "a")

	// A file that fails partway isn't left behind
	oops := errors.New("oops")
	err = repo.Create(ctx, "packs/b", 0644, io.MultiReader(strings.NewReader("b"), iotest.ErrReader(oops)))
	is.True(errors.Is(err, oops))
	_, err = os.Stat(filepath.Join(dir, "packs", "b"))
	is.True(errors.Is(err, fs.ErrNotExist))
}
