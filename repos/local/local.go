package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/matthewmueller/chunky/repos"
	"github.com/matthewmueller/virt"
)

func New(fsys repos.FS) *Repo {
	return &Repo{fsys}
}

type Repo struct {
	fsys repos.FS
}

var _ repos.Repo = (*Repo)(nil)
var _ repos.Creator = (*Repo)(nil)

func (r *Repo) Upload(ctx context.Context, file *repos.File) error {
	return r.uploadFile(file)
}

func (r *Repo) uploadFile(file *repos.File) error {
	if file.IsDir() {
		if err := r.fsys.MkdirAll(file.Path, file.Mode); err != nil {
			return fmt.Errorf("repo: unable to create directory %q: %w", file.Path, err)
		}
		return nil
	}
	if err := r.fsys.WriteFile(file.Path, file.Data, file.Mode); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("repo: unable to write file %q: %w", file.Path, err)
		}
		if err := r.fsys.MkdirAll(filepath.Dir(file.Path), 0755); err != nil {
			return fmt.Errorf("repo: unable to create directory %q: %w", file.Path, err)
		}
		if err := r.fsys.WriteFile(file.Path, file.Data, file.Mode); err != nil {
			return fmt.Errorf("repo: unable to write file %q: %w", file.Path, err)
		}
	}
	return nil
}

func (r *Repo) Create(ctx context.Context, path string, mode fs.FileMode, from io.Reader) error {
	file, err := r.fsys.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if errors.Is(err, os.ErrNotExist) {
		if err := r.fsys.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return fmt.Errorf("repo: unable to create directory %q: %w", path, err)
		}
		file, err = r.fsys.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	}
	if err != nil {
		return fmt.Errorf("repo: unable to create file %q: %w", path, err)
	}
	if _, err := io.Copy(file, from); err != nil {
		file.Close()
		return errors.Join(fmt.Errorf("repo: unable to write file %q: %w", path, err), r.fsys.RemoveAll(path))
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("repo: unable to write file %q: %w", path, err)
	}
	return nil
}

func (r *Repo) Download(ctx context.Context, path string) (*repos.File, error) {
	return virt.From(r.fsys, path)
}

func (r *Repo) ReadDir(dir string) ([]fs.DirEntry, error) {
	return fs.ReadDir(r.fsys, dir)
}

func (r *Repo) RemoveAll(path string) error {
	return r.fsys.RemoveAll(path)
}

func (r *Repo) Close() error {
	return nil
}
