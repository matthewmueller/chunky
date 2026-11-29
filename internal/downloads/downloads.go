package downloads

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/matthewmueller/chunky/internal/batch"
	"github.com/matthewmueller/chunky/internal/commits"
	"github.com/matthewmueller/chunky/internal/packs"
	"github.com/matthewmueller/chunky/internal/rate"
	"github.com/matthewmueller/chunky/internal/sha256"
	"github.com/matthewmueller/chunky/repos"
	"github.com/matthewmueller/logs"
)

func New(log *slog.Logger, concurrency int) *Downloader {
	return &Downloader{
		// By default, don't limit the download rate
		Limiter: rate.New(0),
		log:     log,
		batch:   batch.New(concurrency),
	}
}

type Downloader struct {
	Limiter rate.Limiter

	log   *slog.Logger
	batch *batch.Batch
}

// Download a revision from a repo to a filesystem
func (d *Downloader) Download(ctx context.Context, from repos.Repo, revision string, to repos.FS) error {
	// Read the commit at the revision
	commit, err := commits.Read(ctx, from, revision)
	if err != nil {
		return fmt.Errorf("downloads: unable to load commit %q: %w", revision, err)
	}

	// Download pack by pack, so each pack is read once and then dropped
	for _, pack := range commit.Packs() {
		if err := d.batch.Add(ctx, func(ctx context.Context) error {
			return d.downloadPack(ctx, from, to, pack)
		}); err != nil {
			return fmt.Errorf("downloads: unable to download pack from batch %q: %w", pack.ID, err)
		}
	}

	// Wait for the downloads to finish
	if err := d.batch.Wait(); err != nil {
		return fmt.Errorf("downloads: unable to download revision %q: %w", revision, err)
	}

	return nil
}

// downloadPack reads the pack once, writing the commit's files in it as they
// go by
func (d *Downloader) downloadPack(ctx context.Context, from repos.Repo, to repos.FS, cp *commits.Pack) error {
	wanted := map[string]bool{}
	for _, cf := range cp.Files {
		wanted[cf.Path] = true
	}
	data, err := d.readPack(ctx, from, cp.ID)
	if err != nil {
		return err
	}
	for fc, err := range packs.Chunks(data) {
		if err != nil {
			return fmt.Errorf("cli: unable to read pack %q: %w", cp.ID, err)
		}
		if !wanted[fc.Path] {
			continue
		}
		delete(wanted, fc.Path)
		if err := d.downloadFile(ctx, from, to, fc); err != nil {
			return err
		}
	}
	for path := range wanted {
		return fmt.Errorf("cli: unable to find file %q in pack %q", path, cp.ID)
	}
	return nil
}

// readPack downloads a pack, still packed
func (d *Downloader) readPack(ctx context.Context, repo repos.Repo, packId string) ([]byte, error) {
	log := logs.Scope(d.log)
	now := time.Now()
	packFile, err := repos.Download(ctx, repo, path.Join("packs", packId))
	if err != nil {
		return nil, fmt.Errorf("cli: unable to download pack %q: %w", packId, err)
	}
	if err := d.Limiter.Use(ctx, len(packFile.Data)); err != nil {
		return nil, err
	}
	log.Debug("downloaded pack",
		slog.String("path", packFile.Path),
		slog.Int("size", len(packFile.Data)),
		slog.Duration("time", time.Since(now)),
	)
	return packFile.Data, nil
}

func (d *Downloader) downloadFile(ctx context.Context, from repos.Repo, to repos.FS, fc *packs.Chunk) error {
	if fc.Mode&fs.ModeSymlink != 0 {
		if err := to.WriteFile(fc.Path, []byte(fc.Data), fc.Mode); err != nil {
			if errors.Is(err, fs.ErrExist) {
				if err := to.RemoveAll(fc.Path); err != nil {
					return fmt.Errorf("cli: unable to remove existing symlink %q: %w", fc.Path, err)
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("cli: unable to create symlink %q: %w", fc.Path, err)
			}
			if err := to.MkdirAll(filepath.Dir(fc.Path), 0755); err != nil {
				return fmt.Errorf("cli: unable to create directory %q: %w", fc.Path, err)
			}
			if err := to.WriteFile(fc.Path, []byte(fc.Data), fc.Mode); err != nil {
				return fmt.Errorf("cli: unable to create symlink %q: %w", fc.Path, err)
			}
		}
		return nil
	}

	// Create the file
	file, err := to.OpenFile(fc.Path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, fc.Mode)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("cli: unable to create file %q: %w", fc.Path, err)
		}
		if err := to.MkdirAll(filepath.Dir(fc.Path), 0755); err != nil {
			return fmt.Errorf("cli: unable to create directory %q: %w", fc.Path, err)
		}
		file, err = to.OpenFile(fc.Path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, fc.Mode)
		if err != nil {
			return fmt.Errorf("cli: unable to create file %q: %w", fc.Path, err)
		}
	}
	defer file.Close()

	return d.writeFile(ctx, from, file, fc)
}

// Cat file data from a repo to a writer
func (d *Downloader) Cat(ctx context.Context, w io.Writer, repo repos.Repo, revision, path string) error {
	// Download the commit
	commit, err := commits.Read(ctx, repo, revision)
	if err != nil {
		return fmt.Errorf("downloads: unable to load commit %q: %w", revision, err)
	}

	// Find the file within the commit
	cf, ok := commit.File(path)
	if !ok {
		return fmt.Errorf("downloads: unable to find file %q in commit %q", path, revision)
	}

	// Find the file chunk within its pack
	data, err := d.readPack(ctx, repo, cf.PackId)
	if err != nil {
		return err
	}
	for fc, err := range packs.Chunks(data) {
		if err != nil {
			return fmt.Errorf("cli: unable to read pack %q: %w", cf.PackId, err)
		}
		if fc.Path == cf.Path {
			return d.writeFile(ctx, repo, w, fc)
		}
	}
	return fmt.Errorf("cli: unable to find file %q in pack %q", cf.Path, cf.PackId)
}

// Write file data to a writer, downloading chunks as necessary and checking hashes
func (d *Downloader) writeFile(ctx context.Context, repo repos.Repo, w io.Writer, fc *packs.Chunk) error {
	hash := sha256.New(fc)

	// If we have the data upfront, return the file early
	if fc.Data != nil || fc.Size == 0 {
		// Check the hash
		if hash.String() != fc.Hash {
			return fmt.Errorf("cli: hash mismatch for file %q: expected %s, got %s", fc.Path, fc.Hash, hash.String())
		}
		if _, err := w.Write(fc.Data); err != nil {
			return fmt.Errorf("cli: unable to write file %q: %w", fc.Path, err)
		}
		return nil
	}

	// A file's chunks are in the order they were packed, so each of its packs
	// is read once, writing the file's chunks as they go by
	refs := fc.Refs
	for len(refs) > 0 {
		packId := refs[0].Pack
		data, err := d.readPack(ctx, repo, packId)
		if err != nil {
			return err
		}
		for bc, err := range packs.Chunks(data) {
			if err != nil {
				return fmt.Errorf("cli: unable to read pack %q: %w", packId, err)
			}
			if bc.Path != "" || bc.Hash != refs[0].Hash {
				continue
			}
			if _, err := w.Write(bc.Data); err != nil {
				return fmt.Errorf("cli: unable to write file %q: %w", fc.Path, err)
			}
			if _, err := hash.Write(bc); err != nil {
				return fmt.Errorf("cli: unable to hash blob %q: %w", bc.Hash, err)
			}
			if refs = refs[1:]; len(refs) == 0 || refs[0].Pack != packId {
				break
			}
		}
		if len(refs) > 0 && refs[0].Pack == packId {
			return fmt.Errorf("cli: unable to find chunk %q in pack %q", refs[0].Hash, packId)
		}
	}

	// Check the hash
	if hash.String() != fc.Hash {
		return fmt.Errorf("cli: hash mismatch for chunked file %q: expected %s, got %s", fc.Path, fc.Hash, hash.String())
	}

	return nil
}
