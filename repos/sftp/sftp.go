package sftp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/matthewmueller/chunky/repos"
	"github.com/matthewmueller/sshx"
	"github.com/pkg/sftp"
)

// Dial opens an SFTP connection and returns a new repository.
func Dial(u *url.URL) (*Repo, error) {
	user, host := u.User.Username(), u.Host

	sshClient, err := sshx.Dial(user, host)
	if err != nil {
		return nil, fmt.Errorf("sftp: unable to dial %s@%s: %w", user, host, err)
	}

	sftpClient, err := sftp.NewClient(sshClient,
		sftp.UseConcurrentReads(true),
		sftp.UseConcurrentWrites(true),
	)
	if err != nil {
		sshClient.Close()
		return nil, err
	}

	dir := strings.TrimPrefix(u.Path, "/")
	closer := func() (err error) {
		err = errors.Join(err, sftpClient.Close())
		err = errors.Join(err, sshClient.Close())
		return err
	}
	return &Repo{sftp: sftpClient, dir: dir, closer: closer}, nil
}

// New creates an SFTP repository rooted at dir on an existing sftp.Client.
func New(client *sftp.Client, dir string) *Repo {
	return &Repo{sftp: client, dir: dir, closer: func() error { return nil }}
}

type Repo struct {
	sftp   *sftp.Client
	dir    string
	closer func() error
}

var _ repos.Repo = (*Repo)(nil)

func (r *Repo) remotePath(fpath string) string {
	if r.dir == "" {
		return fpath
	}
	if fpath == "." {
		return r.dir
	}
	return path.Join(r.dir, fpath)
}

func (r *Repo) Open(ctx context.Context, fpath string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !fs.ValidPath(fpath) || fpath == "." {
		return nil, fmt.Errorf("sftp: invalid path %q", fpath)
	}
	remote := r.remotePath(fpath)
	f, err := r.sftp.Open(remote)
	if err != nil {
		return nil, fmt.Errorf("sftp: unable to open %q: %w", remote, err)
	}
	return f, nil
}

func (r *Repo) Write(ctx context.Context, fpath string, from io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !fs.ValidPath(fpath) || fpath == "." {
		return fmt.Errorf("sftp: invalid path %q", fpath)
	}
	remote := r.remotePath(fpath)
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	tmp := remote + ".tmp." + hex.EncodeToString(b[:])

	f, err := r.sftp.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("sftp: unable to create %q: %w", tmp, err)
		}
		if dir := path.Dir(remote); dir != "." {
			if err := r.sftp.MkdirAll(dir); err != nil {
				return fmt.Errorf("sftp: unable to create directory %q: %w", dir, err)
			}
		}
		f, err = r.sftp.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if err != nil {
			return fmt.Errorf("sftp: unable to create %q: %w", tmp, err)
		}
	}

	if _, err := io.Copy(f, from); err != nil {
		f.Close()
		r.sftp.Remove(tmp)
		return fmt.Errorf("sftp: unable to write %q: %w", remote, err)
	}
	if err := f.Close(); err != nil {
		r.sftp.Remove(tmp)
		return fmt.Errorf("sftp: unable to close %q: %w", remote, err)
	}

	if err := r.sftp.PosixRename(tmp, remote); err != nil {
		// Fall back for servers without posix-rename@openssh.com
		r.sftp.Remove(remote)
		if err2 := r.sftp.Rename(tmp, remote); err2 != nil {
			r.sftp.Remove(tmp)
			return fmt.Errorf("sftp: unable to rename %q to %q: %w", tmp, remote, err2)
		}
	}
	return nil
}

func (r *Repo) Stat(ctx context.Context, fpath string) (fs.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !fs.ValidPath(fpath) {
		return nil, fmt.Errorf("sftp: invalid path %q", fpath)
	}
	remote := r.remotePath(fpath)
	info, err := r.sftp.Stat(remote)
	if err != nil {
		return nil, fmt.Errorf("sftp: unable to stat %q: %w", remote, err)
	}
	return info, nil
}

func (r *Repo) ReadDir(ctx context.Context, dir string) ([]fs.DirEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !fs.ValidPath(dir) {
		return nil, fmt.Errorf("sftp: invalid dir %q", dir)
	}
	remote := r.remotePath(dir)
	fis, err := r.sftp.ReadDir(remote)
	if err != nil {
		return nil, fmt.Errorf("sftp: unable to read directory %q: %w", remote, err)
	}
	des := make([]fs.DirEntry, len(fis))
	for i, fi := range fis {
		des[i] = fs.FileInfoToDirEntry(fi)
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
		return fmt.Errorf("sftp: invalid path %q", fpath)
	}
	remote := r.remotePath(fpath)
	if err := r.sftp.Remove(remote); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("sftp: unable to remove %q: %w", remote, err)
	}
	return nil
}

func (r *Repo) Close() error {
	return r.closer()
}
