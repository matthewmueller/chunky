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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/matthewmueller/chunky/internal/commits"
	"github.com/matthewmueller/chunky/repos"
	"github.com/matthewmueller/virt"
)

// modeHeader carries a file's mode, since the body only carries its data
const modeHeader = "Chunky-Mode"

// New creates a repository that reads and writes files served by Handler at
// url
func New(url string) *Repo {
	return &Repo{url: strings.TrimSuffix(url, "/")}
}

// DialStream creates a repository served by ServeStream over the streams that
// dial opens, e.g. ssh sessions running ServeStream on their stdin and stdout.
// Each stream carries one request at a time.
func DialStream(dial func(ctx context.Context) (io.ReadWriteCloser, error)) *Repo {
	// The host is only a name, since every connection is a stream from dial
	return &Repo{url: "http://stream", dial: dial}
}

type Repo struct {
	// Client sends the requests, instead of a client that dials url's host,
	// or the streams of DialStream, MaxConns at a time
	Client *http.Client
	// MaxConns limits the connections open at once (default: unlimited)
	MaxConns int

	url    string
	dial   func(ctx context.Context) (io.ReadWriteCloser, error)
	once   sync.Once
	client *http.Client
}

var _ repos.Repo = (*Repo)(nil)
var _ commits.Indexer = (*Repo)(nil)

func (r *Repo) Upload(ctx context.Context, file *repos.File) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, r.fileUrl(file.Path), bytes.NewReader(file.Data))
	if err != nil {
		return fmt.Errorf("http: unable to create upload request for %q: %w", file.Path, err)
	}
	req.Header.Set(modeHeader, strconv.FormatUint(uint64(file.Mode), 10))
	if _, err := r.do(req); err != nil {
		return fmt.Errorf("http: unable to upload %q: %w", file.Path, err)
	}
	return nil
}

func (r *Repo) Download(ctx context.Context, fpath string) (*repos.File, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.fileUrl(fpath), nil)
	if err != nil {
		return nil, fmt.Errorf("http: unable to create download request for %q: %w", fpath, err)
	}
	res, err := r.do(req)
	if err != nil {
		return nil, fmt.Errorf("http: unable to download %q: %w", fpath, err)
	}
	mode, err := strconv.ParseUint(res.header.Get(modeHeader), 10, 32)
	if err != nil {
		return nil, fmt.Errorf("http: unable to parse the mode of %q: %w", fpath, err)
	}
	return &repos.File{
		Path: fpath,
		Data: res.body,
		Mode: fs.FileMode(mode),
	}, nil
}

func (r *Repo) ReadDir(dir string) ([]fs.DirEntry, error) {
	// A trailing slash lists the directory instead of downloading it
	req, err := http.NewRequest(http.MethodGet, r.fileUrl(dir)+"/", nil)
	if err != nil {
		return nil, fmt.Errorf("http: unable to create read directory request for %q: %w", dir, err)
	}
	res, err := r.do(req)
	if err != nil {
		return nil, fmt.Errorf("http: unable to read directory %q: %w", dir, err)
	}
	var entries []*virt.DirEntry
	if err := json.Unmarshal(res.body, &entries); err != nil {
		return nil, fmt.Errorf("http: unable to decode directory %q: %w", dir, err)
	}
	des := make([]fs.DirEntry, len(entries))
	for i, entry := range entries {
		des[i] = entry
	}
	return des, nil
}

// Index lists the files in the newest commit of each of the repository's
// tags. The server reads them from its own repository, so it's one request
// however many tags there are.
func (r *Repo) Index(ctx context.Context) ([]*commits.File, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.url+"?index", nil)
	if err != nil {
		return nil, fmt.Errorf("http: unable to create index request: %w", err)
	}
	res, err := r.do(req)
	if err != nil {
		return nil, fmt.Errorf("http: unable to index the repository: %w", err)
	}
	decoder, err := zstd.NewReader(nil)
	if err != nil {
		return nil, fmt.Errorf("http: unable to decompress the index: %w", err)
	}
	defer decoder.Close()
	data, err := decoder.DecodeAll(res.body, nil)
	if err != nil {
		return nil, fmt.Errorf("http: unable to decompress the index: %w", err)
	}
	var files []*commits.File
	if err := json.Unmarshal(data, &files); err != nil {
		return nil, fmt.Errorf("http: unable to decode the index: %w", err)
	}
	return files, nil
}

func (r *Repo) RemoveAll(fpath string) error {
	req, err := http.NewRequest(http.MethodDelete, r.fileUrl(fpath), nil)
	if err != nil {
		return fmt.Errorf("http: unable to create remove request for %q: %w", fpath, err)
	}
	if _, err := r.do(req); err != nil {
		return fmt.Errorf("http: unable to remove %q: %w", fpath, err)
	}
	return nil
}

// Close closes the idle connections, which ends their ServeStream on the
// server
func (r *Repo) Close() error {
	r.httpClient().CloseIdleConnections()
	return nil
}

func (r *Repo) httpClient() *http.Client {
	r.once.Do(func() {
		if r.Client != nil {
			r.client = r.Client
			return
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.MaxConnsPerHost = r.MaxConns
		if r.dial != nil {
			// The stream already leads to the server
			transport.Proxy = nil
			transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				stream, err := r.dial(ctx)
				if err != nil {
					return nil, err
				}
				return streamConn{stream}, nil
			}
		}
		r.client = &http.Client{Transport: transport}
	})
	return r.client
}

func (r *Repo) fileUrl(fpath string) string {
	if fpath == "." {
		return r.url
	}
	return r.url + "/" + (&url.URL{Path: fpath}).EscapedPath()
}

type response struct {
	header http.Header
	body   []byte
}

// do sends the request, mapping a missing file to fs.ErrNotExist
func (r *Repo) do(req *http.Request) (*response, error) {
	res, err := r.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	switch {
	case res.StatusCode == http.StatusNotFound:
		return nil, fs.ErrNotExist
	case res.StatusCode >= 300:
		return nil, fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(body)))
	}
	return &response{res.Header, body}, nil
}

// Handler serves the repository to Repo. A path with a trailing slash lists
// that directory, and ?index lists the files in its tagged commits.
func Handler(repo repos.Repo) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fpath := strings.TrimPrefix(r.URL.Path, "/")
		dir := fpath == "" || strings.HasSuffix(fpath, "/")
		if fpath = strings.TrimSuffix(fpath, "/"); fpath == "" {
			fpath = "."
		}
		if !fs.ValidPath(fpath) {
			http.Error(w, fmt.Sprintf("invalid path %q", fpath), http.StatusBadRequest)
			return
		}
		var err error
		switch {
		case r.Method == http.MethodGet && r.URL.RawQuery == "index":
			err = serveIndex(r.Context(), w, repo)
		case r.Method == http.MethodGet && dir:
			err = serveDir(w, repo, fpath)
		case r.Method == http.MethodGet:
			err = serveFile(r.Context(), w, repo, fpath)
		case r.Method == http.MethodPut && !dir:
			err = uploadFile(r, repo, fpath)
		// Never the root, which would remove the whole repository
		case r.Method == http.MethodDelete && !dir && fpath != ".":
			err = repo.RemoveAll(fpath)
		default:
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		if errors.Is(err, fs.ErrNotExist) {
			http.Error(w, err.Error(), http.StatusNotFound)
		} else if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
}

func serveIndex(ctx context.Context, w http.ResponseWriter, repo repos.Repo) error {
	files, err := commits.Index(ctx, repo)
	if err != nil {
		return err
	}
	data, err := json.Marshal(files)
	if err != nil {
		return err
	}
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/zstd")
	_, err = w.Write(encoder.EncodeAll(data, nil))
	return err
}

func serveDir(w http.ResponseWriter, repo repos.Repo, dir string) error {
	des, err := repo.ReadDir(dir)
	if err != nil {
		return err
	}
	entries := make([]*virt.DirEntry, len(des))
	for i, de := range des {
		entries[i] = &virt.DirEntry{Path: de.Name(), Mode: de.Type()}
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	_, err = w.Write(data)
	return err
}

func serveFile(ctx context.Context, w http.ResponseWriter, repo repos.Repo, fpath string) error {
	file, err := repo.Download(ctx, fpath)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set(modeHeader, strconv.FormatUint(uint64(file.Mode), 10))
	_, err = w.Write(file.Data)
	return err
}

func uploadFile(r *http.Request, repo repos.Repo, fpath string) error {
	mode, err := strconv.ParseUint(r.Header.Get(modeHeader), 10, 32)
	if err != nil {
		return fmt.Errorf("http: unable to parse the mode of %q: %w", fpath, err)
	}
	// Only permissions and the directory bit, so clients can't create
	// setuid files or other special files in the repository
	fileMode := fs.FileMode(mode) & (fs.ModeDir | fs.ModePerm)
	// A repo that can create the file as it arrives, like one on disk, doesn't
	// have to hold a whole pack in memory. Files that exist, like tags, are
	// read first so a request that fails partway leaves them as they were.
	if creator, ok := repo.(repos.Creator); ok && !fileMode.IsDir() {
		if err := creator.Create(r.Context(), fpath, fileMode, r.Body); !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return fmt.Errorf("http: unable to read %q: %w", fpath, err)
	}
	return repo.Upload(r.Context(), &repos.File{Path: fpath, Data: data, Mode: fileMode})
}

// ServeStream serves the repository to DialStream over one stream, e.g.
// stdin and stdout, until the stream ends or ctx is canceled
func ServeStream(ctx context.Context, repo repos.Repo, r io.Reader, w io.Writer) error {
	listener := &streamListener{stream: &stream{Reader: r, Writer: w, done: make(chan struct{})}}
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
	return fmt.Errorf("http: unable to serve the stream: %w", err)
}

// stream joins a reader and writer. Closing it leaves them open and only
// reports that the server is done with them.
type stream struct {
	io.Reader
	io.Writer
	once sync.Once
	done chan struct{}
}

func (s *stream) Close() error {
	s.once.Do(func() { close(s.done) })
	return nil
}

// streamListener accepts its one connection, then waits for it to close
type streamListener struct {
	stream   *stream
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

// streamConn is a stream as the net.Conn that net/http reads and writes.
// Streams have no deadlines.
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
