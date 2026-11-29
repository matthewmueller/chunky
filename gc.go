package chunky

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"slices"
	"time"

	"github.com/matthewmueller/chunky/internal/commits"
	"github.com/matthewmueller/chunky/internal/tags"
	"github.com/matthewmueller/chunky/repos"
	"github.com/matthewmueller/logs"
)

const (
	// DefaultGCKeep is the default number of newest commits kept per tag.
	DefaultGCKeep = 10
	// DefaultGCGrace is the default minimum age before unreferenced files are swept.
	DefaultGCGrace = time.Hour
)

type GC struct {
	Repo repos.Repo
	// Keep is the number of newest distinct commits to keep per tag (default: 10).
	Keep int
	// Grace skips removing unreferenced files modified more recently than Grace
	// so in-flight uploads are never swept (default: 1h). Pass a pointer to 0 to
	// sweep immediately.
	Grace *time.Duration
	// ExtraCommits lists additional commit IDs to treat as live (e.g. an active deploy).
	ExtraCommits []string
}

type GCResult struct {
	RemovedCommits int
	RemovedObjects int
	ReclaimedBytes int64
}

func (in *GC) validate() (err error) {
	if in.Repo == nil {
		err = errors.Join(err, errors.New("missing 'repo'"))
	}
	if in.Keep < 0 {
		err = errors.Join(err, errors.New("keep cannot be negative"))
	}
	if in.Grace != nil && *in.Grace < 0 {
		err = errors.Join(err, errors.New("grace cannot be negative"))
	}
	return err
}

// GC removes commits, objects, and staging files not reachable from the newest
// Keep entries of each tag (or ExtraCommits) and older than Grace.
func (c *Client) GC(ctx context.Context, in *GC) (*GCResult, error) {
	if err := in.validate(); err != nil {
		return nil, fmt.Errorf("gc: invalid input: %w", err)
	}
	log := logs.Scope(c.log)
	now := time.Now()
	if err := repos.CheckFormat(ctx, in.Repo); err != nil {
		return nil, err
	}

	keep := in.Keep
	if keep == 0 {
		keep = DefaultGCKeep
	}
	grace := DefaultGCGrace
	if in.Grace != nil {
		grace = *in.Grace
	}
	cutoff := time.Now().Add(-grace)

	// Mark live commits from tags + ExtraCommits.
	liveCommits := map[string]struct{}{}
	for _, cid := range in.ExtraCommits {
		if cid != "" {
			liveCommits[cid] = struct{}{}
		}
	}
	allTags, err := tags.ReadAll(ctx, in.Repo)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("gc: unable to read tags: %w", err)
	}
	for _, tag := range allTags {
		kept := 0
		seen := map[string]bool{}
		for _, entry := range slices.Backward(tag.History) {
			if seen[entry.Commit] {
				continue
			}
			seen[entry.Commit] = true
			liveCommits[entry.Commit] = struct{}{}
			kept++
			if kept >= keep {
				break
			}
		}
	}

	// Mark every object referenced by live commits (and also by any recent
	// unreferenced commits inside the grace window, so we never orphan them).
	commitEntries, err := in.Repo.ReadDir(ctx, "commits")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("gc: unable to read commits: %w", err)
	}

	var deadCommits []string
	var deadCommitBytes []int64
	for _, de := range commitEntries {
		if de.IsDir() {
			continue
		}
		cid := de.Name()
		if _, live := liveCommits[cid]; live {
			continue
		}
		info, err := de.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("gc: unable to stat commit %q: %w", cid, err)
		}
		if grace > 0 && !info.ModTime().Before(cutoff) {
			// Keep objects referenced by recent commits within grace window too.
			liveCommits[cid] = struct{}{}
			continue
		}
		deadCommits = append(deadCommits, cid)
		deadCommitBytes = append(deadCommitBytes, info.Size())
	}

	liveObjects := map[string]struct{}{}
	for cid := range liveCommits {
		commit, err := commits.Read(ctx, in.Repo, cid)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("gc: unable to read live commit %q: %w", cid, err)
		}
		for _, f := range commit.Files() {
			for _, h := range f.ObjectHashes() {
				liveObjects[h] = struct{}{}
			}
		}
	}

	res := &GCResult{}

	// Sweep dead commits.
	for i, cid := range deadCommits {
		if err := in.Repo.Remove(ctx, path.Join("commits", cid)); err != nil {
			return nil, fmt.Errorf("gc: unable to remove commit %q: %w", cid, err)
		}
		res.RemovedCommits++
		res.ReclaimedBytes += deadCommitBytes[i]
	}

	// Sweep unreferenced objects older than grace.
	shards, err := in.Repo.ReadDir(ctx, "objects")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("gc: unable to read objects: %w", err)
	}
	for _, shard := range shards {
		if !shard.IsDir() {
			continue
		}
		shardDir := path.Join("objects", shard.Name())
		entries, err := in.Repo.ReadDir(ctx, shardDir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("gc: unable to read object shard %q: %w", shardDir, err)
		}
		for _, de := range entries {
			if de.IsDir() {
				continue
			}
			h := shard.Name() + de.Name()
			if _, live := liveObjects[h]; live {
				continue
			}
			info, err := de.Info()
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("gc: unable to stat object %s: %w", h, err)
			}
			if grace > 0 && !info.ModTime().Before(cutoff) {
				continue
			}
			if err := in.Repo.Remove(ctx, path.Join(shardDir, de.Name())); err != nil {
				return nil, fmt.Errorf("gc: unable to remove object %s: %w", h, err)
			}
			res.RemovedObjects++
			res.ReclaimedBytes += info.Size()
		}
	}

	// Sweep stale temp staging files.
	tmpEntries, err := in.Repo.ReadDir(ctx, "tmp")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("gc: unable to read tmp: %w", err)
	}
	for _, de := range tmpEntries {
		if de.IsDir() {
			continue
		}
		info, err := de.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("gc: unable to stat tmp %q: %w", de.Name(), err)
		}
		if grace > 0 && !info.ModTime().Before(cutoff) {
			continue
		}
		if err := in.Repo.Remove(ctx, path.Join("tmp", de.Name())); err != nil {
			return nil, fmt.Errorf("gc: unable to remove tmp %q: %w", de.Name(), err)
		}
		res.ReclaimedBytes += info.Size()
	}

	log.Debug("garbage collected repo",
		slog.Int("keep", keep),
		slog.Duration("grace", grace),
		slog.Int("live_commits", len(liveCommits)),
		slog.Int("live_objects", len(liveObjects)),
		slog.Int("removed_commits", res.RemovedCommits),
		slog.Int("removed_objects", res.RemovedObjects),
		slog.Int64("reclaimed_bytes", res.ReclaimedBytes),
		slog.Duration("in", time.Since(now)),
	)
	return res, nil
}
