package http_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/matryer/is"
	"github.com/matthewmueller/chunky"
	"github.com/matthewmueller/chunky/internal/commits"
	"github.com/matthewmueller/chunky/internal/objects"
	"github.com/matthewmueller/chunky/internal/stream"
	"github.com/matthewmueller/chunky/repos"
	http_repo "github.com/matthewmueller/chunky/repos/http"
	"github.com/matthewmueller/chunky/repos/local"
	"github.com/matthewmueller/logs"
	"github.com/matthewmueller/virt"
)

func httpServer(t testing.TB, dir string) *httptest.Server {
	t.Helper()
	repo, err := local.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	server := httptest.NewServer(http.StripPrefix("/repo", http_repo.Handler(repo)))
	t.Cleanup(server.Close)
	return server
}

func TestUploadDownload(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	log := logs.Discard()
	server := httpServer(t, t.TempDir())

	from := virt.Tree{
		"a.txt":     &virt.File{Data: []byte("a"), Mode: 0644},
		"b.txt":     &virt.File{Data: []byte("b"), Mode: 0644},
		"dir/c.txt": &virt.File{Data: []byte("c"), Mode: 0755},
	}

	repo := http_repo.New(server.URL + "/repo")
	repo.Client = server.Client()
	chky := chunky.New(log)
	revision, err := chky.Upload(ctx, &chunky.Upload{
		From: from,
		To:   repo,
	})
	is.NoErr(err)
	is.True(revision != "")

	// Second upload uses /v1/plan and sends only the changed object
	from["b.txt"].Data = []byte("b2")
	revision, err = chky.Upload(ctx, &chunky.Upload{
		From: from,
		To:   repo,
	})
	is.NoErr(err)
	is.True(revision != "")

	toFs := virt.OS(t.TempDir())
	err = chky.Download(ctx, &chunky.Download{
		From:     repo,
		To:       toFs,
		Revision: "latest",
	})
	is.NoErr(err)

	data, err := fs.ReadFile(toFs, "a.txt")
	is.NoErr(err)
	is.Equal(string(data), "a")
	data, err = fs.ReadFile(toFs, "b.txt")
	is.NoErr(err)
	is.Equal(string(data), "b2")
	data, err = fs.ReadFile(toFs, "dir/c.txt")
	is.NoErr(err)
	is.Equal(string(data), "c")
	stat, err := toFs.Lstat("dir/c.txt")
	is.NoErr(err)
	is.Equal(stat.Mode().Perm(), fs.FileMode(0755))
}

func TestDialServeStreamSingleConnection(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	repoDir := t.TempDir()
	localRepo, err := local.Open(repoDir)
	is.NoErr(err)
	defer localRepo.Close()

	var dials atomic.Int32
	serveErrs := make(chan error, 4)
	repo := http_repo.DialStream(func(ctx context.Context) (io.ReadWriteCloser, error) {
		dials.Add(1)
		clientConn, serverConn := net.Pipe()
		go func() {
			err := http_repo.ServeStream(ctx, localRepo, serverConn, serverConn)
			serverConn.Close()
			serveErrs <- err
		}()
		return clientConn, nil
	})

	chky := chunky.New(logs.Discard())
	from := virt.Tree{
		"a.txt": &virt.File{Data: []byte("hello"), Mode: 0644},
		"b.txt": &virt.File{Data: []byte("world"), Mode: 0644},
	}

	rev, err := chky.Upload(ctx, &chunky.Upload{From: from, To: repo})
	is.NoErr(err)
	is.True(rev != "")
	// Both /v1/plan and /v1/push reused a single keep-alive stream
	is.Equal(dials.Load(), int32(1))

	is.NoErr(repo.Close())
	is.NoErr(<-serveErrs)

	outDir := t.TempDir()
	is.NoErr(chky.Download(ctx, &chunky.Download{From: localRepo, To: virt.OS(outDir), Revision: rev}))
	data, err := fs.ReadFile(virt.OS(outDir), "a.txt")
	is.NoErr(err)
	is.Equal(string(data), "hello")
}

func TestPushRejectsCorruptObject(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	server := httpServer(t, t.TempDir())
	repo := http_repo.New(server.URL + "/repo")
	repo.Client = server.Client()

	var buf bytes.Buffer
	sw := stream.NewWriter(&buf)
	wrongHash := objects.Hash([]byte("expected"))
	is.NoErr(sw.WriteFrame(stream.KindObject, wrongHash, objects.Encode([]byte("tampered"))))

	_, err := repo.Push(ctx, &buf)
	is.True(err != nil)
	is.True(strings.Contains(err.Error(), "hash mismatch"))
}

func TestPushRejectsCommitWithMissingObject(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	server := httpServer(t, t.TempDir())
	repo := http_repo.New(server.URL + "/repo")
	repo.Client = server.Client()

	c := commits.New("alice", time.Now().UTC())
	c.Add(&commits.File{
		Path: "a.txt",
		Mode: 0644,
		Size: 5,
		Hash: objects.Hash([]byte("missing-bytes")),
	})
	packed, err := c.Pack()
	is.NoErr(err)

	var buf bytes.Buffer
	sw := stream.NewWriter(&buf)
	is.NoErr(sw.WriteFrame(stream.KindCommit, c.ID(), packed))

	_, err = repo.Push(ctx, &buf)
	is.True(err != nil)
	is.True(strings.Contains(err.Error(), "missing object"))
}

func TestNotExist(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	server := httpServer(t, t.TempDir())
	repo := http_repo.New(server.URL + "/repo")
	repo.Client = server.Client()

	_, err := repo.Open(ctx, "commits/missing")
	is.True(errors.Is(err, fs.ErrNotExist))
	_, err = repo.Stat(ctx, "commits/missing")
	is.True(errors.Is(err, fs.ErrNotExist))
	_, err = repo.ReadDir(ctx, "commits")
	is.True(errors.Is(err, fs.ErrNotExist))
}

func TestInvalidPath(t *testing.T) {
	is := is.New(t)
	server := httpServer(t, t.TempDir())

	res, err := server.Client().Get(server.URL + "/repo/tags/../../secret")
	is.NoErr(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	is.NoErr(err)
	is.Equal(res.StatusCode, http.StatusBadRequest)
	is.Equal(string(body), "invalid path \"tags/../../secret\"\n")
}

func TestRemove(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	server := httpServer(t, t.TempDir())
	repo := http_repo.New(server.URL + "/repo")
	repo.Client = server.Client()

	is.NoErr(repos.WriteFile(ctx, repo, "tags/v1", []byte("a")))
	is.NoErr(repo.Remove(ctx, "tags/v1"))
	_, err := repo.Open(ctx, "tags/v1")
	is.True(errors.Is(err, fs.ErrNotExist))

	// Removing a missing path is not an error
	is.NoErr(repo.Remove(ctx, "tags/v1"))

	// The root can't be removed
	req, err := http.NewRequest(http.MethodDelete, server.URL+"/repo/", nil)
	is.NoErr(err)
	res, err := server.Client().Do(req)
	is.NoErr(err)
	res.Body.Close()
	is.Equal(res.StatusCode, http.StatusMethodNotAllowed)
}
