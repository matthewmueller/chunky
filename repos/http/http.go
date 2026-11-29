package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/matthewmueller/chunky/internal/commits"
	"github.com/matthewmueller/chunky/internal/objects"
	"github.com/matthewmueller/chunky/internal/stream"
	"github.com/matthewmueller/chunky/internal/tags"
	"github.com/matthewmueller/chunky/repos"
)

// New creates a repository that talks to Handler at url.
func New(rawUrl string) *Repo {
	return &Repo{url: strings.TrimSuffix(rawUrl, "/")}
}

// DialStream creates a repository served by ServeStream over the streams that
// dial opens, e.g. an ssh session's stdin and stdout. Defaults to MaxConns=1
// so HTTP/1.1 keep-alive reuses a single stream for Plan and Push.
func DialStream(dial func(ctx context.Context) (io.ReadWriteCloser, error)) *Repo {
	return &Repo{url: "http://stream", dial: dial, MaxConns: 1}
}

type Repo struct {
	// Client overrides the default HTTP client.
	Client *http.Client
	// MaxConns caps open connections (default: 1 for DialStream, unlimited for New).
	MaxConns int

	url    string
	dial   func(ctx context.Context) (io.ReadWriteCloser, error)
	once   sync.Once
	client *http.Client
}

var _ repos.Repo = (*Repo)(nil)
var _ repos.Pusher = (*Repo)(nil)

func (r *Repo) httpClient() *http.Client {
	if r.Client != nil {
		return r.Client
	}
	r.once.Do(func() {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		if r.MaxConns > 0 {
			tr.MaxConnsPerHost = r.MaxConns
			tr.MaxIdleConnsPerHost = r.MaxConns
		}
		if r.dial != nil {
			tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
				rwc, err := r.dial(ctx)
				if err != nil {
					return nil, err
				}
				return streamConn{rwc}, nil
			}
			// Disable compression negotiation on raw local/ssh streams; payloads
			// are already selectively zstd-compressed.
			tr.DisableCompression = true
		}
		r.client = &http.Client{Transport: tr}
	})
	return r.client
}

func (r *Repo) fileUrl(fpath string) string {
	if fpath == "." || fpath == "" {
		return r.url
	}
	return r.url + "/" + (&url.URL{Path: fpath}).EscapedPath()
}

func (r *Repo) Open(ctx context.Context, fpath string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.fileUrl(fpath), nil)
	if err != nil {
		return nil, fmt.Errorf("http: unable to create open request for %q: %w", fpath, err)
	}
	res, err := r.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("http: unable to open %q: %w", fpath, err)
	}
	if err := checkStatus(res); err != nil {
		res.Body.Close()
		return nil, fmt.Errorf("http: unable to open %q: %w", fpath, err)
	}
	return res.Body, nil
}

func (r *Repo) Write(ctx context.Context, fpath string, from io.Reader) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, r.fileUrl(fpath), from)
	if err != nil {
		return fmt.Errorf("http: unable to create write request for %q: %w", fpath, err)
	}
	res, err := r.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("http: unable to write %q: %w", fpath, err)
	}
	defer drainClose(res.Body)
	if err := checkStatus(res); err != nil {
		return fmt.Errorf("http: unable to write %q: %w", fpath, err)
	}
	return nil
}

func (r *Repo) Stat(ctx context.Context, fpath string) (fs.FileInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, r.fileUrl(fpath), nil)
	if err != nil {
		return nil, fmt.Errorf("http: unable to create stat request for %q: %w", fpath, err)
	}
	res, err := r.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("http: unable to stat %q: %w", fpath, err)
	}
	defer drainClose(res.Body)
	if err := checkStatus(res); err != nil {
		return nil, fmt.Errorf("http: unable to stat %q: %w", fpath, err)
	}
	size, _ := strconv.ParseInt(res.Header.Get("Content-Length"), 10, 64)
	modTime, _ := http.ParseTime(res.Header.Get("Last-Modified"))
	isDir := res.Header.Get("Chunky-Dir") == "1"
	return &dirEntry{
		EntryName: path.Base(fpath),
		EntryDir:  isDir,
		EntrySize: size,
		EntryTime: modTime,
	}, nil
}

func (r *Repo) ReadDir(ctx context.Context, dir string) ([]fs.DirEntry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.fileUrl(dir)+"/", nil)
	if err != nil {
		return nil, fmt.Errorf("http: unable to create readdir request for %q: %w", dir, err)
	}
	res, err := r.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("http: unable to read directory %q: %w", dir, err)
	}
	defer drainClose(res.Body)
	if err := checkStatus(res); err != nil {
		return nil, fmt.Errorf("http: unable to read directory %q: %w", dir, err)
	}
	var entries []*dirEntry
	if err := json.NewDecoder(res.Body).Decode(&entries); err != nil {
		return nil, fmt.Errorf("http: unable to decode directory %q: %w", dir, err)
	}
	des := make([]fs.DirEntry, len(entries))
	for i, e := range entries {
		des[i] = e
	}
	return des, nil
}

func (r *Repo) Remove(ctx context.Context, fpath string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, r.fileUrl(fpath), nil)
	if err != nil {
		return fmt.Errorf("http: unable to create remove request for %q: %w", fpath, err)
	}
	res, err := r.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("http: unable to remove %q: %w", fpath, err)
	}
	defer drainClose(res.Body)
	if err := checkStatus(res); err != nil {
		return fmt.Errorf("http: unable to remove %q: %w", fpath, err)
	}
	return nil
}

// Plan asks the server which of the given object hashes it does not yet store.
func (r *Repo) Plan(ctx context.Context, hashes []string) ([]string, error) {
	body, err := encodeZstdJson(hashes)
	if err != nil {
		return nil, fmt.Errorf("http: unable to encode plan: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url+"/v1/plan", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("http: unable to create plan request: %w", err)
	}
	req.Header.Set("Content-Type", "application/zstd")
	res, err := r.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("http: unable to plan upload: %w", err)
	}
	defer drainClose(res.Body)
	if err := checkStatus(res); err != nil {
		return nil, fmt.Errorf("http: unable to plan upload: %w", err)
	}
	var missing []string
	if err := decodeZstdJson(res.Body, &missing); err != nil {
		return nil, fmt.Errorf("http: unable to decode plan response: %w", err)
	}
	return missing, nil
}

// Push streams framed missing objects and the final commit manifest in one request.
func (r *Repo) Push(ctx context.Context, body io.Reader) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url+"/v1/push", body)
	if err != nil {
		return "", fmt.Errorf("http: unable to create push request: %w", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := r.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("http: unable to push upload: %w", err)
	}
	defer drainClose(res.Body)
	if err := checkStatus(res); err != nil {
		return "", fmt.Errorf("http: unable to push upload: %w", err)
	}
	var resp pushResponse
	if err := json.NewDecoder(res.Body).Decode(&resp); err != nil {
		return "", fmt.Errorf("http: unable to decode push response: %w", err)
	}
	return resp.Commit, nil
}

// Close closes idle connections, ending any open DialStream sessions.
func (r *Repo) Close() error {
	if r.client != nil {
		r.client.CloseIdleConnections()
	}
	return nil
}

type pushResponse struct {
	Commit string `json:"commit"`
}

func checkStatus(res *http.Response) error {
	switch {
	case res.StatusCode == http.StatusNotFound:
		return fs.ErrNotExist
	case res.StatusCode >= 300:
		body, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		msg := strings.TrimSpace(string(body))
		if strings.Contains(msg, repos.ErrUnsupportedFormat.Error()) {
			return fmt.Errorf("%w: %s", repos.ErrUnsupportedFormat, msg)
		}
		return fmt.Errorf("%s: %s", res.Status, msg)
	}
	return nil
}

func drainClose(rc io.ReadCloser) {
	io.Copy(io.Discard, io.LimitReader(rc, 64*1024))
	rc.Close()
}

type toucher interface {
	Touch(ctx context.Context, fpath string) error
}

// Handler serves repo over HTTP, supporting both the base Repo routes and the
// 2-RTT /v1/plan + /v1/push streaming upload protocol.
func Handler(repo repos.Repo) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawPath := strings.TrimPrefix(r.URL.Path, "/")
		if r.Method == http.MethodPost {
			switch rawPath {
			case "v1/plan":
				writeError(w, handlePlan(r.Context(), w, r, repo))
				return
			case "v1/push":
				writeError(w, handlePush(r.Context(), w, r, repo))
				return
			default:
				http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
				return
			}
		}

		dir := rawPath == "" || strings.HasSuffix(rawPath, "/")
		fpath := strings.TrimSuffix(rawPath, "/")
		if fpath == "" {
			fpath = "."
		}
		if !fs.ValidPath(fpath) {
			http.Error(w, fmt.Sprintf("invalid path %q", fpath), http.StatusBadRequest)
			return
		}

		var err error
		switch {
		case r.Method == http.MethodGet && dir:
			err = serveDir(r.Context(), w, repo, fpath)
		case r.Method == http.MethodGet:
			err = serveFile(r.Context(), w, repo, fpath)
		case r.Method == http.MethodHead && !dir:
			err = serveStat(r.Context(), w, repo, fpath)
		case r.Method == http.MethodPut && !dir:
			err = repo.Write(r.Context(), fpath, r.Body)
		case r.Method == http.MethodDelete && !dir && fpath != ".":
			err = repo.Remove(r.Context(), fpath)
		default:
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		writeError(w, err)
	})
}

type badRequestError struct{ err error }

func (e badRequestError) Error() string { return e.err.Error() }
func (e badRequestError) Unwrap() error { return e.err }

func writeError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	if _, ok := errors.AsType[badRequestError](err); ok {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if errors.Is(err, fs.ErrNotExist) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if errors.Is(err, repos.ErrUnsupportedFormat) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

func handlePlan(ctx context.Context, w http.ResponseWriter, r *http.Request, repo repos.Repo) error {
	if err := repos.CheckFormat(ctx, repo); err != nil {
		return err
	}
	var hashes []string
	if err := decodeZstdJson(r.Body, &hashes); err != nil {
		return badRequestError{fmt.Errorf("http: unable to decode plan: %w", err)}
	}
	t, hasTouch := repo.(toucher)
	seen := make(map[string]struct{}, len(hashes))
	missing := []string{}
	for _, h := range hashes {
		if !objects.ValidHash(h) {
			return badRequestError{fmt.Errorf("http: invalid object hash %q", h)}
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		objPath := objects.Path(h)
		if _, err := repo.Stat(ctx, objPath); nil == err {
			// Refresh mtime so concurrent GC doesn't sweep this object before push completes.
			if hasTouch {
				t.Touch(ctx, objPath)
			}
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		missing = append(missing, h)
	}
	data, err := encodeZstdJson(missing)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/zstd")
	_, err = w.Write(data)
	return err
}

func handlePush(ctx context.Context, w http.ResponseWriter, r *http.Request, repo repos.Repo) error {
	if err := repos.Init(ctx, repo); err != nil {
		return err
	}
	sr, err := stream.NewReader(r.Body)
	if err != nil {
		return badRequestError{err}
	}
	// Allow slight codec/manifest overhead above MaxSize.
	const maxFramePayload = objects.MaxSize + 1024*1024

	var commitId string
	for {
		frame, err := sr.Next(maxFramePayload)
		if err == io.EOF {
			break
		}
		if err != nil {
			return badRequestError{err}
		}
		switch frame.Kind {
		case stream.KindObject:
			if err := objects.Verify(frame.Payload, frame.Key); err != nil {
				return badRequestError{err}
			}
			objPath := objects.Path(frame.Key)
			if _, err := repo.Stat(ctx, objPath); nil == err {
				continue
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err := repo.Write(ctx, objPath, bytes.NewReader(frame.Payload)); err != nil {
				return err
			}

		case stream.KindCommit:
			if commitId != "" {
				return badRequestError{errors.New("http: duplicate commit frame")}
			}
			commit, err := commits.Unpack(frame.Payload)
			if err != nil {
				return badRequestError{err}
			}
			if commit.ID() == "" || commit.ID() != frame.Key {
				return badRequestError{fmt.Errorf("http: commit id mismatch %q != %q", commit.ID(), frame.Key)}
			}
			commitPath := path.Join("commits", commit.ID())
			if !fs.ValidPath(commitPath) || path.Dir(commitPath) != "commits" {
				return badRequestError{fmt.Errorf("http: invalid commit id %q", commit.ID())}
			}
			// Verify every object referenced by the commit exists before publishing.
			checked := map[string]struct{}{}
			for _, f := range commit.Files() {
				for _, h := range f.ObjectHashes() {
					if !objects.ValidHash(h) {
						return badRequestError{fmt.Errorf("http: invalid object hash %q in commit", h)}
					}
					if _, ok := checked[h]; ok {
						continue
					}
					if _, err := repo.Stat(ctx, objects.Path(h)); err != nil {
						if errors.Is(err, fs.ErrNotExist) {
							return badRequestError{fmt.Errorf("http: commit references missing object %s", h)}
						}
						return err
					}
					checked[h] = struct{}{}
				}
			}
			if err := repos.WriteFile(ctx, repo, commitPath, frame.Payload); err != nil {
				return err
			}
			tagged := &tags.Tagged{Commit: commit.ID(), At: commit.CreatedAt(), User: commit.User()}
			if err := tags.Set(ctx, repo, "latest", tagged); err != nil {
				return err
			}
			commitId = commit.ID()

		default:
			return badRequestError{fmt.Errorf("http: unknown frame kind %d", frame.Kind)}
		}
	}
	if commitId == "" {
		return badRequestError{errors.New("http: push stream ended without a commit")}
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(&pushResponse{Commit: commitId})
}

func serveDir(ctx context.Context, w http.ResponseWriter, repo repos.Repo, dir string) error {
	des, err := repo.ReadDir(ctx, dir)
	if err != nil {
		return err
	}
	entries := make([]*dirEntry, len(des))
	for i, de := range des {
		e := &dirEntry{EntryName: de.Name(), EntryDir: de.IsDir()}
		if info, err := de.Info(); nil == err {
			e.EntrySize = info.Size()
			e.EntryTime = info.ModTime().UTC()
		}
		entries[i] = e
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(entries)
}

func serveFile(ctx context.Context, w http.ResponseWriter, repo repos.Repo, fpath string) error {
	rc, err := repo.Open(ctx, fpath)
	if err != nil {
		return err
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	_, err = io.Copy(w, rc)
	return err
}

func serveStat(ctx context.Context, w http.ResponseWriter, repo repos.Repo, fpath string) error {
	info, err := repo.Stat(ctx, fpath)
	if err != nil {
		return err
	}
	if info.IsDir() {
		w.Header().Set("Chunky-Dir", "1")
	} else {
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	}
	if !info.ModTime().IsZero() {
		w.Header().Set("Last-Modified", info.ModTime().UTC().Format(http.TimeFormat))
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func encodeZstdJson(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithLowerEncoderMem(true))
	if err != nil {
		return nil, err
	}
	defer enc.Close()
	return enc.EncodeAll(raw, nil), nil
}

func decodeZstdJson(r io.Reader, dst any) error {
	dec, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
	if err != nil {
		return err
	}
	defer dec.Close()
	return json.NewDecoder(dec).Decode(dst)
}

// dirEntry implements both fs.DirEntry and fs.FileInfo for HTTP directory
// listings and HEAD responses.
type dirEntry struct {
	EntryName string    `json:"name"`
	EntryDir  bool      `json:"dir,omitempty"`
	EntrySize int64     `json:"size,omitempty"`
	EntryTime time.Time `json:"mod_time,omitempty"`
}

var _ fs.DirEntry = (*dirEntry)(nil)
var _ fs.FileInfo = (*dirEntry)(nil)

func (e *dirEntry) Name() string               { return e.EntryName }
func (e *dirEntry) IsDir() bool                { return e.EntryDir }
func (e *dirEntry) Size() int64                { return e.EntrySize }
func (e *dirEntry) ModTime() time.Time         { return e.EntryTime }
func (e *dirEntry) Sys() any                   { return nil }
func (e *dirEntry) Info() (fs.FileInfo, error) { return e, nil }
func (e *dirEntry) Type() fs.FileMode {
	if e.EntryDir {
		return fs.ModeDir
	}
	return 0
}
func (e *dirEntry) Mode() fs.FileMode {
	if e.EntryDir {
		return fs.ModeDir | 0755
	}
	return 0644
}

// ServeStream serves repo to DialStream over one byte stream (e.g. stdin and
// stdout) until the stream closes or ctx is canceled.
func ServeStream(ctx context.Context, repo repos.Repo, r io.Reader, w io.Writer) error {
	listener := &streamListener{stream: &byteStream{Reader: r, Writer: w, done: make(chan struct{})}}
	server := &http.Server{
		Handler:     Handler(repo),
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	stop := context.AfterFunc(ctx, func() { server.Close() })
	defer stop()
	err := server.Serve(listener)
	switch {
	case errors.Is(err, net.ErrClosed):
		return nil
	case errors.Is(err, http.ErrServerClosed):
		return ctx.Err()
	}
	return fmt.Errorf("http: unable to serve stream: %w", err)
}

type byteStream struct {
	io.Reader
	io.Writer
	once sync.Once
	done chan struct{}
}

func (s *byteStream) Close() error {
	s.once.Do(func() { close(s.done) })
	return nil
}

type streamListener struct {
	stream   *byteStream
	accepted bool
}

func (l *streamListener) Accept() (net.Conn, error) {
	if !l.accepted {
		l.accepted = true
		return streamConn{l.stream}, nil
	}
	<-l.stream.done
	return nil, net.ErrClosed
}

func (l *streamListener) Close() error   { return l.stream.Close() }
func (l *streamListener) Addr() net.Addr { return streamAddr{} }

type streamConn struct {
	io.ReadWriteCloser
}

func (streamConn) LocalAddr() net.Addr              { return streamAddr{} }
func (streamConn) RemoteAddr() net.Addr             { return streamAddr{} }
func (streamConn) SetDeadline(time.Time) error      { return nil }
func (streamConn) SetReadDeadline(time.Time) error  { return nil }
func (streamConn) SetWriteDeadline(time.Time) error { return nil }

type streamAddr struct{}

func (streamAddr) Network() string { return "stream" }
func (streamAddr) String() string  { return "stream" }
