package chunky

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path"
	"slices"
	"sync"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/matthewmueller/chunky/internal/chunker"
	"github.com/matthewmueller/chunky/internal/chunkyignore"
	"github.com/matthewmueller/chunky/internal/commits"
	"github.com/matthewmueller/chunky/internal/objects"
	"github.com/matthewmueller/chunky/internal/rate"
	"github.com/matthewmueller/chunky/internal/stream"
	"github.com/matthewmueller/chunky/internal/tags"
	"github.com/matthewmueller/chunky/repos"
	"github.com/matthewmueller/logs"
	"golang.org/x/sync/errgroup"
)

type Upload struct {
	From   repos.ReadFS
	To     repos.Repo
	User   string
	Tags   []string
	Paths  []string
	Ignore func(string) bool

	// MinChunkSize is the minimum FastCDC chunk size (default: 64KiB)
	MinChunkSize string
	minChunkSize int

	// MaxChunkSize is the maximum single-object / chunk size (default: 512KiB)
	MaxChunkSize string
	maxChunkSize int

	// LimitUpload is the maximum upload rate per second (default: unlimited)
	LimitUpload string
	limitUpload int

	// Concurrency is the number of concurrent scan/upload workers (default: num cpus)
	Concurrency *int
	concurrency int
}

func (in *Upload) validate() (err error) {
	if in.From == nil {
		err = errors.Join(err, errors.New("missing from filesystem"))
	}
	if in.To == nil {
		err = errors.Join(err, errors.New("missing to repository"))
	}
	if in.User == "" {
		u, uerr := currentUser()
		if uerr != nil {
			return uerr
		}
		in.User = u
	}
	for _, tag := range in.Tags {
		switch tag {
		case "latest":
			err = errors.Join(err, errors.New("tag cannot be 'latest'"))
		case "":
			err = errors.Join(err, errors.New("tag cannot be empty"))
		}
	}
	if len(in.Paths) == 0 {
		in.Paths = []string{"."}
	}
	if in.Ignore == nil && in.From != nil {
		in.Ignore = chunkyignore.FromFS(in.From)
	}

	if in.MinChunkSize != "" {
		v, err2 := humanize.ParseBytes(in.MinChunkSize)
		if err2 != nil {
			err = errors.Join(err, fmt.Errorf("invalid min chunk size: %w", err2))
		} else {
			in.minChunkSize = int(v)
		}
	} else {
		in.minChunkSize = int(chunker.DefaultMinSize)
	}

	if in.MaxChunkSize != "" {
		v, err2 := humanize.ParseBytes(in.MaxChunkSize)
		if err2 != nil {
			err = errors.Join(err, fmt.Errorf("invalid max chunk size: %w", err2))
		} else {
			in.maxChunkSize = int(v)
		}
	} else {
		in.maxChunkSize = int(chunker.DefaultMaxSize)
	}

	if in.LimitUpload != "" {
		v, err2 := humanize.ParseBytes(in.LimitUpload)
		if err2 != nil {
			err = errors.Join(err, fmt.Errorf("invalid upload limit: %w", err2))
		} else {
			in.limitUpload = int(v)
		}
	} else {
		in.limitUpload = 0
	}

	if in.minChunkSize > in.maxChunkSize {
		err = errors.Join(err, errors.New("min chunk size cannot be greater than max chunk size"))
	}
	if in.maxChunkSize > objects.MaxSize {
		err = errors.Join(err, fmt.Errorf("max chunk size cannot exceed %d bytes", objects.MaxSize))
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

// objectSource locates the raw bytes of an object in the source filesystem.
type objectSource struct {
	path   string
	offset int64
	length int
}

// Upload scans From in parallel, negotiates missing content-addressed objects,
// streams only missing objects plus the commit to To, and updates tags.
func (c *Client) Upload(ctx context.Context, in *Upload) (string, error) {
	if err := in.validate(); err != nil {
		return "", fmt.Errorf("invalid upload input: %w", err)
	}
	log := logs.Scope(c.log)
	now := time.Now()

	// Scan local files in parallel using bounded scratch buffers.
	files, sources, err := in.scan(ctx, log)
	if err != nil {
		return "", err
	}
	log.Debug("scanned files",
		slog.Int("files", len(files)),
		slog.Int("objects", len(sources)),
		slog.Duration("in", time.Since(now)),
	)

	createdAt := time.Now().UTC()
	commit := commits.New(in.User, createdAt)
	for _, f := range files {
		commit.Add(f)
	}
	commitId := commit.ID()
	commitData, err := commit.Pack()
	if err != nil {
		return "", fmt.Errorf("unable to pack commit %q: %w", commitId, err)
	}

	hashes := make([]string, 0, len(sources))
	for h := range sources {
		hashes = append(hashes, h)
	}
	slices.Sort(hashes)

	lim := rate.New(in.limitUpload)

	if pusher, ok := in.To.(repos.Pusher); ok {
		if err := pushStream(ctx, log, in.From, pusher, hashes, sources, commitId, commitData, lim); err != nil {
			return "", err
		}
	} else {
		if err := pushDirect(ctx, log, in.From, in.To, hashes, sources, commit, commitData, lim, in.concurrency); err != nil {
			return "", err
		}
	}

	tagged := &tags.Tagged{Commit: commitId, At: createdAt, User: in.User}
	for _, name := range in.Tags {
		if err := tags.Append(ctx, in.To, name, tagged); err != nil {
			return "", fmt.Errorf("unable to tag commit %q as %q: %w", commitId, name, err)
		}
	}
	log.Debug("upload complete",
		slog.String("commit", commitId),
		slog.Uint64("size", commit.Size()),
		slog.Duration("in", time.Since(now)),
	)
	return commitId, nil
}

func (in *Upload) scan(ctx context.Context, log *slog.Logger) ([]*commits.File, map[string]objectSource, error) {
	var paths []string
	seen := map[string]struct{}{}
	for _, p := range in.Paths {
		if err := fs.WalkDir(in.From, p, func(fpath string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if in.Ignore(fpath) {
				if d.IsDir() {
					log.Debug("ignoring directory", slog.String("path", fpath))
					return fs.SkipDir
				}
				log.Debug("ignoring file", slog.String("path", fpath))
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if _, dup := seen[fpath]; dup {
				return nil
			}
			seen[fpath] = struct{}{}
			paths = append(paths, fpath)
			return nil
		}); err != nil {
			return nil, nil, fmt.Errorf("unable to walk directory %q: %w", p, err)
		}
	}

	files := make([]*commits.File, len(paths))
	var mu sync.Mutex
	sources := make(map[string]objectSource, len(paths))

	// Reuse chunker/read scratch buffers across workers so scanning never
	// allocates per file.
	scratchPool := sync.Pool{
		New: func() any {
			b := make([]byte, in.maxChunkSize)
			return &b
		},
	}

	eg, gctx := errgroup.WithContext(ctx)
	eg.SetLimit(in.concurrency)

	for i, fpath := range paths {
		eg.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			bp := scratchPool.Get().(*[]byte)
			defer scratchPool.Put(bp)

			cf, fileSources, err := scanFile(in.From, fpath, in.minChunkSize, in.maxChunkSize, *bp)
			if err != nil {
				return err
			}
			files[i] = cf
			if len(fileSources) > 0 {
				mu.Lock()
				for h, src := range fileSources {
					if _, exists := sources[h]; !exists {
						sources[h] = src
					}
				}
				mu.Unlock()
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, nil, err
	}
	return files, sources, nil
}

func scanFile(fsys repos.ReadFS, fpath string, minChunk, maxChunk int, scratch []byte) (*commits.File, map[string]objectSource, error) {
	info, err := fsys.Lstat(fpath)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to lstat file %q: %w", fpath, err)
	}
	cf := &commits.File{
		Path:    fpath,
		Mode:    info.Mode(),
		Size:    info.Size(),
		ModTime: info.ModTime().Unix(),
	}

	// Store symlinks inline without opening their targets.
	if info.Mode()&fs.ModeSymlink != 0 {
		link, err := fsys.Readlink(fpath)
		if err != nil {
			return nil, nil, fmt.Errorf("unable to read symlink %q: %w", fpath, err)
		}
		cf.Link = link
		cf.Size = int64(len(link))
		return cf, nil, nil
	}

	if info.Size() == 0 {
		return cf, nil, nil
	}

	f, err := fsys.Open(fpath)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to open file %q: %w", fpath, err)
	}
	defer f.Close()

	// Small/medium files fit in one object without chunking.
	if info.Size() <= int64(maxChunk) {
		n, err := io.ReadFull(f, scratch[:info.Size()])
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return nil, nil, fmt.Errorf("unable to read file %q: %w", fpath, err)
		}
		data := scratch[:n]
		cf.Size = int64(n)
		if n == 0 {
			return cf, nil, nil
		}
		h := objects.Hash(data)
		cf.Hash = h
		return cf, map[string]objectSource{
			h: {path: fpath, offset: 0, length: n},
		}, nil
	}

	// Large files are content-defined chunked in a single streaming pass.
	ch := chunker.New(f, uint(minChunk), uint(maxChunk))
	whole := sha256.New()
	srcs := map[string]objectSource{}
	var offset int64
	for {
		chunk, err := ch.Next(scratch)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("unable to chunk file %q: %w", fpath, err)
		}
		whole.Write(chunk.Data)
		h := objects.Hash(chunk.Data)
		cf.Chunks = append(cf.Chunks, h)
		if _, exists := srcs[h]; !exists {
			srcs[h] = objectSource{path: fpath, offset: offset, length: len(chunk.Data)}
		}
		offset += int64(len(chunk.Data))
	}
	cf.Size = offset
	cf.Hash = hex.EncodeToString(whole.Sum(nil))
	return cf, srcs, nil
}

// fileMissing groups missing object ranges belonging to one source file so
// each changed file is opened once and read in offset order.
type missingChunk struct {
	hash   string
	offset int64
	length int
}

func groupMissingByFile(missing []string, sources map[string]objectSource) (paths []string, grouped map[string][]missingChunk) {
	grouped = map[string][]missingChunk{}
	for _, h := range missing {
		src, ok := sources[h]
		if !ok {
			continue
		}
		grouped[src.path] = append(grouped[src.path], missingChunk{
			hash:   h,
			offset: src.offset,
			length: src.length,
		})
	}
	paths = make([]string, 0, len(grouped))
	for p, chunks := range grouped {
		slices.SortFunc(chunks, func(a, b missingChunk) int {
			if a.offset < b.offset {
				return -1
			}
			if a.offset > b.offset {
				return 1
			}
			return 0
		})
		paths = append(paths, p)
	}
	slices.Sort(paths)
	return paths, grouped
}

// pushStream negotiates missing objects via Plan (1 RTT), then streams missing
// objects and the commit manifest in a single Push request (1 RTT, O(1) RAM).
func pushStream(
	ctx context.Context,
	log *slog.Logger,
	from repos.ReadFS,
	pusher repos.Pusher,
	hashes []string,
	sources map[string]objectSource,
	commitId string,
	commitData []byte,
	lim rate.Limiter,
) error {
	now := time.Now()
	missing, err := pusher.Plan(ctx, hashes)
	if err != nil {
		return fmt.Errorf("unable to plan upload: %w", err)
	}
	log.Debug("planned upload",
		slog.Int("total", len(hashes)),
		slog.Int("missing", len(missing)),
		slog.Int("reused", len(hashes)-len(missing)),
		slog.Duration("in", time.Since(now)),
	)

	filePaths, grouped := groupMissingByFile(missing, sources)
	pr, pw := io.Pipe()

	pushStart := time.Now()
	var rawBytes, wireBytes int64
	writeErr := make(chan error, 1)
	go func() {
		raw, wire, err := writePushStream(ctx, from, filePaths, grouped, commitId, commitData, pw)
		rawBytes = raw
		wireBytes = wire
		pw.CloseWithError(err)
		writeErr <- err
	}()

	gotId, pushErr := pusher.Push(ctx, rate.NewReader(ctx, pr, lim))
	// Ensure the writer goroutine unblocks if Push returns early on error.
	pr.Close()
	werr := <-writeErr
	if pushErr != nil {
		return pushErr
	}
	if werr != nil {
		return werr
	}
	if gotId != commitId {
		return fmt.Errorf("upload: server returned commit %q, expected %q", gotId, commitId)
	}
	log.Debug("pushed upload stream",
		slog.String("commit", commitId),
		slog.Int("objects", len(missing)),
		slog.Int64("raw_bytes", rawBytes),
		slog.Int64("wire_bytes", wireBytes),
		slog.Duration("in", time.Since(pushStart)),
	)
	return nil
}

func writePushStream(
	ctx context.Context,
	from repos.ReadFS,
	filePaths []string,
	grouped map[string][]missingChunk,
	commitId string,
	commitData []byte,
	w io.Writer,
) (rawBytes, wireBytes int64, err error) {
	sw := stream.NewWriter(w)
	var buf []byte
	for _, fpath := range filePaths {
		if err := ctx.Err(); err != nil {
			return rawBytes, wireBytes, err
		}
		if err := readChunks(from, fpath, grouped[fpath], &buf, func(hash string, raw []byte) error {
			encoded := objects.Encode(raw)
			rawBytes += int64(len(raw))
			wireBytes += int64(len(encoded))
			return sw.WriteFrame(stream.KindObject, hash, encoded)
		}); err != nil {
			return rawBytes, wireBytes, err
		}
	}
	wireBytes += int64(len(commitData))
	return rawBytes, wireBytes, sw.WriteFrame(stream.KindCommit, commitId, commitData)
}

// pushDirect uploads directly to a non-Pusher Repo (local or sftp).
func pushDirect(
	ctx context.Context,
	log *slog.Logger,
	from repos.ReadFS,
	to repos.Repo,
	hashes []string,
	sources map[string]objectSource,
	commit *commits.Commit,
	commitData []byte,
	lim rate.Limiter,
	concurrency int,
) error {
	if err := repos.Create(ctx, to); err != nil {
		return err
	}

	planStart := time.Now()
	missing, err := findMissingDirect(ctx, log, to, hashes)
	if err != nil {
		return err
	}
	log.Debug("planned direct upload",
		slog.Int("total", len(hashes)),
		slog.Int("missing", len(missing)),
		slog.Int("reused", len(hashes)-len(missing)),
		slog.Duration("in", time.Since(planStart)),
	)

	writeStart := time.Now()
	var mu sync.Mutex
	var rawBytes, storedBytes int64
	filePaths, grouped := groupMissingByFile(missing, sources)
	eg, gctx := errgroup.WithContext(ctx)
	eg.SetLimit(concurrency)

	for _, fpath := range filePaths {
		chunks := grouped[fpath]
		eg.Go(func() error {
			var buf []byte
			return readChunks(from, fpath, chunks, &buf, func(hash string, raw []byte) error {
				encoded := objects.Encode(raw)
				mu.Lock()
				rawBytes += int64(len(raw))
				storedBytes += int64(len(encoded))
				mu.Unlock()
				return to.Write(gctx, objects.Path(hash), rate.NewReader(gctx, bytes.NewReader(encoded), lim))
			})
		})
	}
	if err := eg.Wait(); err != nil {
		return err
	}

	commitId := commit.ID()
	if err := to.Write(ctx, path.Join("commits", commitId), rate.NewReader(ctx, bytes.NewReader(commitData), lim)); err != nil {
		return fmt.Errorf("unable to upload commit %q: %w", commitId, err)
	}
	tagged := &tags.Tagged{Commit: commitId, At: commit.CreatedAt(), User: commit.User()}
	if err := tags.Set(ctx, to, "latest", tagged); err != nil {
		return fmt.Errorf("unable to tag commit %q as latest: %w", commitId, err)
	}
	log.Debug("wrote direct upload",
		slog.String("commit", commitId),
		slog.Int("objects", len(missing)),
		slog.Int64("raw_bytes", rawBytes),
		slog.Int64("stored_bytes", storedBytes),
		slog.Duration("in", time.Since(writeStart)),
	)
	return nil
}

type localToucher interface {
	Touch(ctx context.Context, fpath string) error
}

// findMissingDirect checks object presence directly when to is local (fast Stat),
// or falls back to reading tagged commits for remote dumb stores (like SFTP) to
// avoid thousands of Stat round trips.
func findMissingDirect(ctx context.Context, log *slog.Logger, to repos.Repo, hashes []string) ([]string, error) {
	if t, isLocal := to.(localToucher); isLocal {
		var missing []string
		for _, h := range hashes {
			objPath := objects.Path(h)
			if _, err := to.Stat(ctx, objPath); nil == err {
				t.Touch(ctx, objPath)
				continue
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			missing = append(missing, h)
		}
		return missing, nil
	}

	known := map[string]struct{}{}
	allTags, err := tags.ReadAll(ctx, to)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("unable to read tags: %w", err)
	}
	seenCommits := map[string]bool{}
	for _, tag := range allTags {
		if len(tag.History) == 0 {
			continue
		}
		cid := tag.Newest()
		if seenCommits[cid] {
			continue
		}
		seenCommits[cid] = true
		c, err := commits.Read(ctx, to, cid)
		if err != nil {
			return nil, fmt.Errorf("unable to read commit %s for tag %q: %w", cid, tag.Name, err)
		}
		for _, f := range c.Files() {
			for _, h := range f.ObjectHashes() {
				known[h] = struct{}{}
			}
		}
	}
	log.Debug("indexed tagged commits", slog.Int("commits", len(seenCommits)), slog.Int("objects", len(known)))

	var missing []string
	for _, h := range hashes {
		if _, ok := known[h]; !ok {
			missing = append(missing, h)
		}
	}
	return missing, nil
}

// readChunks opens fpath once and reads each requested (offset, length) range
// in ascending offset order, invoking fn with the raw bytes.
func readChunks(fsys repos.ReadFS, fpath string, chunks []missingChunk, buf *[]byte, fn func(hash string, raw []byte) error) error {
	f, err := fsys.Open(fpath)
	if err != nil {
		return fmt.Errorf("unable to open %q: %w", fpath, err)
	}
	defer f.Close()

	seeker, canSeek := f.(io.Seeker)
	var pos int64
	for _, ch := range chunks {
		if ch.offset != pos {
			if canSeek {
				if _, err := seeker.Seek(ch.offset, io.SeekStart); err != nil {
					return fmt.Errorf("unable to seek %q to %d: %w", fpath, ch.offset, err)
				}
			} else {
				if _, err := io.CopyN(io.Discard, f, ch.offset-pos); err != nil {
					return fmt.Errorf("unable to skip %q to %d: %w", fpath, ch.offset, err)
				}
			}
			pos = ch.offset
		}
		if cap(*buf) < ch.length {
			*buf = make([]byte, ch.length)
		}
		raw := (*buf)[:ch.length]
		if _, err := io.ReadFull(f, raw); err != nil {
			return fmt.Errorf("unable to read %q at %d: %w", fpath, ch.offset, err)
		}
		pos += int64(ch.length)
		if err := fn(ch.hash, raw); err != nil {
			return err
		}
	}
	return nil
}
