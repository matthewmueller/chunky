package local

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/matthewmueller/chunky/repos"
)

// Open opens (creating if needed) a local repository confined to dir via os.Root.
func Open(dir string) (*Repo, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("local: unable to create repository directory %q: %w", dir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("local: unable to open repository root %q: %w", dir, err)
	}
	return &Repo{root: root}, nil
}

// Repo is a local directory-backed repository confined by os.Root.
type Repo struct {
	root *os.Root
}

var _ repos.Repo = (*Repo)(nil)

func (r *Repo) Open(ctx context.Context, fpath string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !fs.ValidPath(fpath) || fpath == "." {
		return nil, fmt.Errorf("local: invalid path %q", fpath)
	}
	f, err := r.root.Open(fpath)
	if err != nil {
		return nil, fmt.Errorf("local: unable to open %q: %w", fpath, err)
	}
	return f, nil
}

func (r *Repo) Write(ctx context.Context, fpath string, from io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !fs.ValidPath(fpath) || fpath == "." {
		return fmt.Errorf("local: invalid path %q", fpath)
	}

	tmpPath, tmpFile, err := r.createTemp()
	if err != nil {
		return fmt.Errorf("local: unable to stage %q: %w", fpath, err)
	}
	cleanup := func() {
		tmpFile.Close()
		r.root.Remove(tmpPath)
	}

	if err := copyContext(ctx, tmpFile, from); err != nil {
		cleanup()
		return fmt.Errorf("local: unable to write %q: %w", fpath, err)
	}
	if err := tmpFile.Close(); err != nil {
		r.root.Remove(tmpPath)
		return fmt.Errorf("local: unable to close staged %q: %w", fpath, err)
	}

	if err := r.root.Rename(tmpPath, fpath); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			r.root.Remove(tmpPath)
			return fmt.Errorf("local: unable to commit %q: %w", fpath, err)
		}
		if dir := path.Dir(fpath); dir != "." {
			if err := r.root.MkdirAll(dir, 0755); err != nil {
				r.root.Remove(tmpPath)
				return fmt.Errorf("local: unable to create directory %q: %w", dir, err)
			}
		}
		if err := r.root.Rename(tmpPath, fpath); err != nil {
			r.root.Remove(tmpPath)
			return fmt.Errorf("local: unable to commit %q: %w", fpath, err)
		}
	}
	return nil
}

func (r *Repo) Stat(ctx context.Context, fpath string) (fs.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !fs.ValidPath(fpath) {
		return nil, fmt.Errorf("local: invalid path %q", fpath)
	}
	info, err := r.root.Stat(fpath)
	if err != nil {
		return nil, fmt.Errorf("local: unable to stat %q: %w", fpath, err)
	}
	return info, nil
}

// Touch refreshes a file's modification time so concurrent GC doesn't sweep
// an object that was just referenced by an upload plan.
func (r *Repo) Touch(ctx context.Context, fpath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !fs.ValidPath(fpath) || fpath == "." {
		return fmt.Errorf("local: invalid path %q", fpath)
	}
	now := time.Now()
	return r.root.Chtimes(fpath, now, now)
}

func (r *Repo) ReadDir(ctx context.Context, dir string) ([]fs.DirEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !fs.ValidPath(dir) {
		return nil, fmt.Errorf("local: invalid dir %q", dir)
	}
	f, err := r.root.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("local: unable to read directory %q: %w", dir, err)
	}
	defer f.Close()
	des, err := f.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("local: unable to read directory %q: %w", dir, err)
	}
	slices.SortFunc(des, func(a, b fs.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})
	return des, nil
}

func (r *Repo) Remove(ctx context.Context, fpath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !fs.ValidPath(fpath) || fpath == "." {
		return fmt.Errorf("local: invalid path %q", fpath)
	}
	if err := r.root.Remove(fpath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("local: unable to remove %q: %w", fpath, err)
	}
	return nil
}

func (r *Repo) Close() error {
	return r.root.Close()
}

func (r *Repo) createTemp() (string, *os.File, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", nil, err
	}
	tmpPath := path.Join("tmp", hex.EncodeToString(b[:]))
	f, err := r.root.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return "", nil, err
		}
		if err := r.root.MkdirAll("tmp", 0755); err != nil {
			return "", nil, err
		}
		f, err = r.root.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			return "", nil, err
		}
	}
	return tmpPath, f, nil
}

func copyContext(ctx context.Context, dst io.Writer, src io.Reader) error {
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}
