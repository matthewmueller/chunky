package chunky

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/matthewmueller/chunky/internal/commits"
	"github.com/matthewmueller/chunky/internal/objects"
	"github.com/matthewmueller/chunky/internal/rate"
	"github.com/matthewmueller/chunky/repos"
	"github.com/matthewmueller/logs"
	"golang.org/x/sync/errgroup"
)

type Download struct {
	From     repos.Repo
	To       repos.FS
	Revision string

	// LimitDownload is the maximum download speed per second (default: unlimited)
	LimitDownload string
	limitDownload int

	// Concurrency is the number of files to materialize concurrently (default: num cpus)
	Concurrency *int
	concurrency int
}

func (in *Download) validate() (err error) {
	if in.From == nil {
		err = errors.Join(err, errors.New("missing 'from' repository"))
	}
	if in.To == nil {
		err = errors.Join(err, errors.New("missing 'to' writable filesystem"))
	}
	if in.Revision == "" {
		err = errors.Join(err, errors.New("missing 'revision'"))
	}

	if in.LimitDownload != "" {
		v, err2 := humanize.ParseBytes(in.LimitDownload)
		if err2 != nil {
			err = errors.Join(err, errors.New("invalid limit download"))
		} else {
			in.limitDownload = int(v)
		}
	} else {
		in.limitDownload = 0
	}

	if in.Concurrency != nil {
		in.concurrency = *in.Concurrency
		if in.concurrency <= 0 {
			err = errors.Join(err, errors.New("invalid concurrency"))
		}
	} else {
		in.concurrency = DefaultConcurrency
	}
	return err
}

// Download materializes a revision from From into To, streaming each file's
// objects directly to disk with bounded memory and end-to-end SHA-256 checks.
func (c *Client) Download(ctx context.Context, in *Download) error {
	if err := in.validate(); err != nil {
		return err
	}
	log := logs.Scope(c.log)
	now := time.Now()

	commit, err := commits.Read(ctx, in.From, in.Revision)
	if err != nil {
		return fmt.Errorf("download: unable to load commit %q: %w", in.Revision, err)
	}

	objectCount := 0
	for _, f := range commit.Files() {
		objectCount += len(f.ObjectHashes())
	}
	log.Debug("downloading revision",
		slog.String("revision", in.Revision),
		slog.String("commit", commit.ID()),
		slog.Int("files", len(commit.Files())),
		slog.Int("objects", objectCount),
		slog.Uint64("size", commit.Size()),
	)

	// Pre-create deduplicated parent directories once so workers avoid
	// redundant ENOENT retries and MkdirAll calls.
	if err := createParentDirs(in.To, commit.Files()); err != nil {
		return err
	}

	lim := rate.New(in.limitDownload)
	eg, gctx := errgroup.WithContext(ctx)
	eg.SetLimit(in.concurrency)

	for _, f := range commit.Files() {
		eg.Go(func() error {
			return materializeFile(gctx, in.From, in.To, f, lim)
		})
	}
	if err := eg.Wait(); err != nil {
		return fmt.Errorf("download: unable to download revision %q: %w", in.Revision, err)
	}
	log.Debug("downloaded revision",
		slog.String("commit", commit.ID()),
		slog.Int("files", len(commit.Files())),
		slog.Int("objects", objectCount),
		slog.Uint64("size", commit.Size()),
		slog.Duration("in", time.Since(now)),
	)
	return nil
}

func createParentDirs(to repos.FS, files []*commits.File) error {
	// "." creates the target directory itself for files at the root
	dirs := map[string]struct{}{".": {}}
	for _, f := range files {
		dirs[filepath.Dir(f.Path)] = struct{}{}
	}
	sorted := make([]string, 0, len(dirs))
	for d := range dirs {
		sorted = append(sorted, d)
	}
	slices.Sort(sorted)
	for _, d := range sorted {
		if err := to.MkdirAll(d, 0755); err != nil {
			return fmt.Errorf("download: unable to create directory %q: %w", d, err)
		}
	}
	return nil
}

func materializeFile(ctx context.Context, from repos.Repo, to repos.FS, cf *commits.File, lim rate.Limiter) error {
	if cf.Mode&fs.ModeSymlink != 0 {
		if err := to.WriteFile(cf.Path, []byte(cf.Link), cf.Mode); err != nil {
			if errors.Is(err, fs.ErrExist) {
				if err := to.RemoveAll(cf.Path); err != nil {
					return fmt.Errorf("download: unable to remove existing symlink %q: %w", cf.Path, err)
				}
				if err := to.WriteFile(cf.Path, []byte(cf.Link), cf.Mode); err != nil {
					return fmt.Errorf("download: unable to create symlink %q: %w", cf.Path, err)
				}
				return nil
			}
			return fmt.Errorf("download: unable to create symlink %q: %w", cf.Path, err)
		}
		return nil
	}

	file, err := to.OpenFile(cf.Path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, cf.Mode.Perm())
	if err != nil {
		return fmt.Errorf("download: unable to create file %q: %w", cf.Path, err)
	}
	if err := streamFile(ctx, from, file, cf, lim); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("download: unable to close file %q: %w", cf.Path, err)
	}
	return nil
}

func streamFile(ctx context.Context, from repos.Repo, w io.Writer, cf *commits.File, lim rate.Limiter) error {
	if cf.Mode&fs.ModeSymlink != 0 {
		_, err := io.WriteString(w, cf.Link)
		return err
	}
	if cf.Size == 0 {
		return nil
	}

	hashes := cf.ObjectHashes()
	if len(hashes) == 0 {
		return fmt.Errorf("download: file %q has size %d but no objects", cf.Path, cf.Size)
	}

	// Single-object files are verified directly by objects.Copy against cf.Hash.
	if len(hashes) == 1 && len(cf.Chunks) == 0 {
		rc, err := from.Open(ctx, objects.Path(hashes[0]))
		if err != nil {
			return fmt.Errorf("download: unable to open object %s for %q: %w", hashes[0], cf.Path, err)
		}
		defer rc.Close()
		return objects.Copy(w, rate.NewReader(ctx, rc, lim), cf.Hash, nil)
	}

	// Chunked files verify every chunk hash AND the whole-file hash in one pass.
	whole := sha256.New()
	for _, h := range hashes {
		if err := ctx.Err(); err != nil {
			return err
		}
		rc, err := from.Open(ctx, objects.Path(h))
		if err != nil {
			return fmt.Errorf("download: unable to open chunk %s for %q: %w", h, cf.Path, err)
		}
		err = objects.Copy(w, rate.NewReader(ctx, rc, lim), h, whole)
		rc.Close()
		if err != nil {
			return fmt.Errorf("download: unable to read chunk %s for %q: %w", h, cf.Path, err)
		}
	}
	if got := hex.EncodeToString(whole.Sum(nil)); got != cf.Hash {
		return fmt.Errorf("download: hash mismatch for %q: expected %s, got %s", cf.Path, cf.Hash, got)
	}
	return nil
}
