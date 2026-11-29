package http_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/matryer/is"
	"github.com/matthewmueller/chunky"
	http_repo "github.com/matthewmueller/chunky/repos/http"
	"github.com/matthewmueller/chunky/repos/local"
	"github.com/matthewmueller/logs"
	"github.com/matthewmueller/virt"
	"golang.org/x/sync/errgroup"
)

func httpServer(t testing.TB, dir string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.StripPrefix("/repo", http_repo.Handler(local.New(virt.OS(dir)))))
	t.Cleanup(server.Close)
	return server
}

func TestUploadDownload(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	log := logs.Default()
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

	// Upload again so the index reads the commits served over HTTP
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
	is.Equal(stat.Mode(), fs.FileMode(0755))
}

func TestNotExist(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	server := httpServer(t, t.TempDir())
	repo := http_repo.New(server.URL + "/repo")
	repo.Client = server.Client()

	_, err := repo.Download(ctx, "commits/missing")
	is.True(errors.Is(err, fs.ErrNotExist))
	_, err = repo.ReadDir("commits")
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

func TestRemoveAll(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	server := httpServer(t, t.TempDir())
	repo := http_repo.New(server.URL + "/repo")
	repo.Client = server.Client()

	is.NoErr(repo.Upload(ctx, &virt.File{Path: "tags/v1", Data: []byte("a"), Mode: 0644}))
	is.NoErr(repo.RemoveAll("tags/v1"))
	_, err := repo.Download(ctx, "tags/v1")
	is.True(errors.Is(err, fs.ErrNotExist))

	// Like os.RemoveAll, a missing path is not an error
	is.NoErr(repo.RemoveAll("tags/v1"))

	// The root can't be removed
	req, err := http.NewRequest(http.MethodDelete, server.URL+"/repo/", nil)
	is.NoErr(err)
	res, err := server.Client().Do(req)
	is.NoErr(err)
	res.Body.Close()
	is.Equal(res.StatusCode, http.StatusMethodNotAllowed)
}

func TestStream(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	log := logs.Default()
	host := local.New(virt.OS(t.TempDir()))

	// Each stream is a net.Pipe served by its own ServeStream, like an ssh
	// session running a server on the host
	streams := new(errgroup.Group)
	repo := http_repo.New("http://chunky")
	repo.MaxConns = 2
	repo.Dial = func(context.Context) (io.ReadWriteCloser, error) {
		client, server := net.Pipe()
		streams.Go(func() error { return http_repo.ServeStream(ctx, host, server, server) })
		return client, nil
	}

	from := virt.Tree{
		"a.txt":     &virt.File{Data: []byte("a"), Mode: 0644},
		"dir/b.txt": &virt.File{Data: []byte("b"), Mode: 0755},
	}
	chky := chunky.New(log)
	revision, err := chky.Upload(ctx, &chunky.Upload{From: from, To: repo})
	is.NoErr(err)
	is.True(revision != "")

	toFs := virt.OS(t.TempDir())
	err = chky.Download(ctx, &chunky.Download{From: repo, To: toFs, Revision: revision})
	is.NoErr(err)
	data, err := fs.ReadFile(toFs, "dir/b.txt")
	is.NoErr(err)
	is.Equal(string(data), "b")

	des, err := repo.ReadDir("commits")
	is.NoErr(err)
	is.Equal(len(des), 1)

	is.NoErr(repo.RemoveAll("tags/latest"))
	_, err = repo.Download(ctx, "tags/latest")
	is.True(errors.Is(err, fs.ErrNotExist))

	// Close ends every stream, so each ServeStream returns
	is.NoErr(repo.Close())
	is.NoErr(streams.Wait())
}
