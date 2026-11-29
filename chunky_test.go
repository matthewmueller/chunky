package chunky_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matryer/is"
	"github.com/matthewmueller/chunky"
	"github.com/matthewmueller/chunky/repos"
	"github.com/matthewmueller/chunky/repos/local"
	"github.com/matthewmueller/logs"
	"github.com/matthewmueller/virt"
)

func openLocal(t testing.TB, dir string) *local.Repo {
	t.Helper()
	repo, err := local.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	return repo
}

func countObjects(t testing.TB, dir string) int {
	t.Helper()
	root := filepath.Join(dir, "objects")
	shards, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, shard := range shards {
		if !shard.IsDir() {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(root, shard.Name()))
		if err != nil {
			t.Fatal(err)
		}
		total += len(entries)
	}
	return total
}

func TestSymlink(t *testing.T) {
	is := is.New(t)
	log := logs.Default()
	chky := chunky.New(log)
	ctx := context.Background()

	from := virt.OS("testdata/symlink")
	to := openLocal(t, t.TempDir())

	revision, err := chky.Upload(ctx, &chunky.Upload{
		From: from,
		To:   to,
	})
	is.NoErr(err)
	is.True(revision != "")

	dir := t.TempDir()
	err = chky.Download(ctx, &chunky.Download{
		From:     to,
		To:       virt.OS(dir),
		Revision: "latest",
	})
	is.NoErr(err)

	info, err := os.Lstat(filepath.Join(dir, "from.txt"))
	is.NoErr(err)
	is.Equal(info.Name(), "from.txt")
	is.Equal(info.Mode()&fs.ModeSymlink, fs.ModeSymlink)
	target, err := os.Readlink(filepath.Join(dir, "from.txt"))
	is.NoErr(err)
	is.Equal(target, "to.txt")
}

func TestDanglingSymlink(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	chky := chunky.New(logs.Discard())

	srcDir := t.TempDir()
	is.NoErr(os.Symlink("does-not-exist.txt", filepath.Join(srcDir, "broken")))
	to := openLocal(t, t.TempDir())

	rev, err := chky.Upload(ctx, &chunky.Upload{From: virt.OS(srcDir), To: to})
	is.NoErr(err)
	is.True(rev != "")

	outDir := t.TempDir()
	is.NoErr(chky.Download(ctx, &chunky.Download{From: to, To: virt.OS(outDir), Revision: rev}))
	target, err := os.Readlink(filepath.Join(outDir, "broken"))
	is.NoErr(err)
	is.Equal(target, "does-not-exist.txt")
}

const kib = 1024
const mib = 1024 * kib

func makeData(amount int) []byte {
	data := make([]byte, amount)
	for i := range amount {
		data[i] = byte(i % 256)
	}
	return data
}

func TestLargeSmallFile(t *testing.T) {
	is := is.New(t)
	log := logs.Default()
	chky := chunky.New(log)
	ctx := context.Background()

	largeData := makeData(4 * mib)
	smallData := []byte("This is a small file.")
	modTime := time.Now()
	from := virt.Tree{
		"large.txt": &virt.File{
			Data:    largeData,
			Mode:    0644,
			ModTime: modTime,
		},
		"small.txt": &virt.File{
			Data:    smallData,
			Mode:    0644,
			ModTime: modTime,
		},
		"empty.txt": &virt.File{
			Data:    nil,
			Mode:    0644,
			ModTime: modTime,
		},
	}
	to := openLocal(t, t.TempDir())

	revision, err := chky.Upload(ctx, &chunky.Upload{
		From: from,
		To:   to,
	})
	is.NoErr(err)
	is.True(revision != "")

	dir := t.TempDir()
	err = chky.Download(ctx, &chunky.Download{
		From:     to,
		To:       virt.OS(dir),
		Revision: "latest",
	})
	is.NoErr(err)

	data, err := os.ReadFile(filepath.Join(dir, "large.txt"))
	is.NoErr(err)
	is.Equal(data, largeData)
	stat, err := os.Stat(filepath.Join(dir, "large.txt"))
	is.NoErr(err)
	is.Equal(stat.Size(), int64(len(largeData)))
	is.Equal(stat.Mode(), fs.FileMode(0644))

	data, err = os.ReadFile(filepath.Join(dir, "small.txt"))
	is.NoErr(err)
	is.Equal(data, smallData)

	data, err = os.ReadFile(filepath.Join(dir, "empty.txt"))
	is.NoErr(err)
	is.Equal(len(data), 0)

	// Cat streams both chunked and small files accurately.
	var buf bytes.Buffer
	is.NoErr(chky.Cat(ctx, &chunky.Cat{From: to, To: &buf, Revision: revision, Path: "large.txt"}))
	is.Equal(buf.Bytes(), largeData)

	buf.Reset()
	is.NoErr(chky.Cat(ctx, &chunky.Cat{From: to, To: &buf, Revision: revision, Path: "small.txt"}))
	is.Equal(buf.Bytes(), smallData)
}

func TestPaths(t *testing.T) {
	is := is.New(t)
	log := logs.Default()
	chky := chunky.New(log)
	ctx := context.Background()

	modTime := time.Now()
	from := virt.Tree{
		"sub/a.txt": &virt.File{Data: []byte("a"), Mode: 0644, ModTime: modTime},
		"sub/b.txt": &virt.File{Data: []byte("b"), Mode: 0644, ModTime: modTime},
		"c.txt":     &virt.File{Data: []byte("c"), Mode: 0644, ModTime: modTime},
		"d.txt":     &virt.File{Data: []byte("d"), Mode: 0644, ModTime: modTime},
	}
	to := openLocal(t, t.TempDir())

	revision, err := chky.Upload(ctx, &chunky.Upload{
		From:  from,
		To:    to,
		Paths: []string{"sub", "d.txt"},
	})
	is.NoErr(err)
	is.True(revision != "")

	dir := t.TempDir()
	err = chky.Download(ctx, &chunky.Download{
		From:     to,
		To:       virt.OS(dir),
		Revision: "latest",
	})
	is.NoErr(err)

	data, err := os.ReadFile(filepath.Join(dir, "sub", "a.txt"))
	is.NoErr(err)
	is.Equal(string(data), "a")

	data, err = os.ReadFile(filepath.Join(dir, "sub", "b.txt"))
	is.NoErr(err)
	is.Equal(string(data), "b")

	data, err = os.ReadFile(filepath.Join(dir, "c.txt"))
	is.True(os.IsNotExist(err))
	is.Equal(data, nil)

	data, err = os.ReadFile(filepath.Join(dir, "d.txt"))
	is.NoErr(err)
	is.Equal(string(data), "d")
}

func TestFindCommitMissing(t *testing.T) {
	is := is.New(t)
	chky := chunky.New(logs.Default())
	commit, err := chky.FindCommit(context.Background(), &chunky.FindCommit{
		Repo:     openLocal(t, t.TempDir()),
		Revision: "latest",
	})
	is.True(errors.Is(err, fs.ErrNotExist))
	is.Equal(commit, nil)
}

func tree(a, b string) virt.Tree {
	return virt.Tree{
		"a.txt": &virt.File{Data: []byte(a), Mode: 0644},
		"b.txt": &virt.File{Data: []byte(b), Mode: 0644},
	}
}

func deploy(t testing.TB, host repos.Repo, in *chunky.Upload) (string, error) {
	t.Helper()
	in.To = host
	return chunky.New(logs.Discard()).Upload(context.Background(), in)
}

func readLatest(t testing.TB, host repos.Repo) map[string]string {
	t.Helper()
	is := is.New(t)
	dir := t.TempDir()
	is.NoErr(chunky.New(logs.Discard()).Download(context.Background(), &chunky.Download{
		From:     host,
		To:       virt.OS(dir),
		Revision: "latest",
	}))
	a, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	is.NoErr(err)
	b, err := os.ReadFile(filepath.Join(dir, "b.txt"))
	is.NoErr(err)
	return map[string]string{"a.txt": string(a), "b.txt": string(b)}
}

func TestFindCommitTag(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	chky := chunky.New(logs.Discard())
	host := openLocal(t, t.TempDir())
	first, err := deploy(t, host, &chunky.Upload{From: tree("a", "b")})
	is.NoErr(err)
	second, err := deploy(t, host, &chunky.Upload{From: tree("a", "b2")})
	is.NoErr(err)

	is.NoErr(chky.TagRevision(ctx, &chunky.TagRevision{Repo: host, Tag: "v1", Revision: first}))
	commit, err := chky.FindCommit(ctx, &chunky.FindCommit{Repo: host, Revision: "v1"})
	is.NoErr(err)
	is.Equal(commit.ID(), first)
	is.NoErr(chky.TagRevision(ctx, &chunky.TagRevision{Repo: host, Tag: "v1", Revision: second}))
	commit, err = chky.FindCommit(ctx, &chunky.FindCommit{Repo: host, Revision: "v1"})
	is.NoErr(err)
	is.Equal(commit.ID(), second)
}

func findTag(t testing.TB, host repos.Repo, name string) *chunky.Tag {
	t.Helper()
	is := is.New(t)
	allTags, err := chunky.New(logs.Discard()).ListTags(context.Background(), &chunky.ListTags{Repo: host})
	is.NoErr(err)
	for _, tag := range allTags {
		if tag.Name == name {
			return tag
		}
	}
	t.Fatalf("tag %q not found", name)
	return nil
}

func TestTagHistory(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	chky := chunky.New(logs.Discard())
	host := openLocal(t, t.TempDir())
	first, err := deploy(t, host, &chunky.Upload{From: tree("a", "b")})
	is.NoErr(err)
	second, err := deploy(t, host, &chunky.Upload{From: tree("a", "b2")})
	is.NoErr(err)

	before := time.Now().Add(-time.Second)
	is.NoErr(chky.TagRevision(ctx, &chunky.TagRevision{Repo: host, Tag: "hello", Revision: first, User: "Alice"}))
	is.NoErr(chky.TagRevision(ctx, &chunky.TagRevision{Repo: host, Tag: "hello", Revision: second, User: "Bob"}))
	is.NoErr(chky.TagRevision(ctx, &chunky.TagRevision{Repo: host, Tag: "hello", Revision: first, User: "Carol Smith"}))

	history := findTag(t, host, "hello").History
	is.Equal(len(history), 3)
	is.Equal(history[0].Commit, first)
	is.Equal(history[0].User, "Alice")
	is.Equal(history[1].Commit, second)
	is.Equal(history[1].User, "Bob")
	is.Equal(history[2].Commit, first)
	is.Equal(history[2].User, "Carol Smith")
	is.True(history[0].At.After(before))
	is.True(!history[1].At.Before(history[0].At))
	is.True(!history[2].At.Before(history[1].At))

	commit, err := chky.FindCommit(ctx, &chunky.FindCommit{Repo: host, Revision: "hello"})
	is.NoErr(err)
	is.Equal(commit.ID(), first)

	// A newline in the user can't forge another entry
	is.NoErr(chky.TagRevision(ctx, &chunky.TagRevision{Repo: host, Tag: "hello", Revision: second, User: "Eve\n" + first}))
	history = findTag(t, host, "hello").History
	is.Equal(len(history), 4)
	is.Equal(history[3].Commit, second)
	is.Equal(history[3].User, "Eve\n"+first)
}

func TestTagNewerFields(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	chky := chunky.New(logs.Discard())
	hostDir := t.TempDir()
	host := openLocal(t, hostDir)
	first, err := deploy(t, host, &chunky.Upload{From: tree("a", "b")})
	is.NoErr(err)
	second, err := deploy(t, host, &chunky.Upload{From: tree("a", "b2")})
	is.NoErr(err)

	newer := `{"commit":"` + first + `","at":"2026-11-14T18:02:11Z","user":"Alice","reason":"rollback"}` + "\n"
	is.NoErr(repos.WriteFile(ctx, host, "tags/hello", []byte(newer)))
	history := findTag(t, host, "hello").History
	is.Equal(len(history), 1)
	is.Equal(history[0].Commit, first)
	is.Equal(history[0].User, "Alice")

	is.NoErr(chky.TagRevision(ctx, &chunky.TagRevision{Repo: host, Tag: "hello", Revision: second, User: "Bob"}))
	data, err := os.ReadFile(filepath.Join(hostDir, "tags", "hello"))
	is.NoErr(err)
	is.True(strings.HasPrefix(string(data), newer))
	is.Equal(findTag(t, host, "hello").Newest(), second)
}

func TestTagOldFormat(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	chky := chunky.New(logs.Discard())
	hostDir := t.TempDir()
	host := openLocal(t, hostDir)
	first, err := deploy(t, host, &chunky.Upload{From: tree("a", "b")})
	is.NoErr(err)
	second, err := deploy(t, host, &chunky.Upload{From: tree("a", "b2")})
	is.NoErr(err)

	old := "20241105044435\n" + first + "\n" + second + "\n"
	is.NoErr(repos.WriteFile(ctx, host, "tags/old", []byte(old)))
	history := findTag(t, host, "old").History
	is.Equal(len(history), 3)
	is.Equal(history[0].Commit, "20241105044435")
	is.Equal(history[0].At, time.Date(2024, 11, 5, 4, 44, 35, 0, time.UTC))
	is.Equal(history[2].Commit, second)
	is.Equal(history[2].User, "")
	commit, err := chky.FindCommit(ctx, &chunky.FindCommit{Repo: host, Revision: "old"})
	is.NoErr(err)
	is.Equal(commit.ID(), second)
	is.True(history[2].At.Sub(commit.CreatedAt()).Abs() <= time.Second)

	is.NoErr(chky.TagRevision(ctx, &chunky.TagRevision{Repo: host, Tag: "old", Revision: first, User: "Alice"}))
	data, err := os.ReadFile(filepath.Join(hostDir, "tags", "old"))
	is.NoErr(err)
	is.True(strings.HasPrefix(string(data), old))
	is.Equal(len(findTag(t, host, "old").History), 4)
}

func TestUploadAppendsTags(t *testing.T) {
	is := is.New(t)
	host := openLocal(t, t.TempDir())
	first, err := deploy(t, host, &chunky.Upload{From: tree("a", "b"), Tags: []string{"v2"}, User: "Alice"})
	is.NoErr(err)
	second, err := deploy(t, host, &chunky.Upload{From: tree("a", "b2"), Tags: []string{"v2"}, User: "Bob"})
	is.NoErr(err)
	history := findTag(t, host, "v2").History
	is.Equal(len(history), 2)
	is.Equal(history[0].Commit, first)
	is.Equal(history[0].User, "Alice")
	is.Equal(history[1].Commit, second)
	is.Equal(history[1].User, "Bob")
	is.True(!history[1].At.IsZero())

	history = findTag(t, host, "latest").History
	is.Equal(len(history), 1)
	is.Equal(history[0].Commit, second)
	is.Equal(history[0].User, "Bob")
	is.True(!history[0].At.IsZero())
}

func TestDeleteTag(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	chky := chunky.New(logs.Discard())
	hostDir := t.TempDir()
	host := openLocal(t, hostDir)

	_, err := deploy(t, host, &chunky.Upload{From: tree("a", "b"), Tags: []string{"hello--pr-42"}})
	is.NoErr(err)
	_, err = deploy(t, host, &chunky.Upload{From: tree("a", "b2")})
	is.NoErr(err)
	is.Equal(countObjects(t, hostDir), 3) // a, b, b2

	is.NoErr(chky.DeleteTag(ctx, &chunky.DeleteTag{Repo: host, Tag: "hello--pr-42"}))
	_, err = chky.FindCommit(ctx, &chunky.FindCommit{Repo: host, Revision: "hello--pr-42"})
	is.True(errors.Is(err, fs.ErrNotExist))
	allTags, err := chky.ListTags(ctx, &chunky.ListTags{Repo: host})
	is.NoErr(err)
	is.Equal(len(allTags), 1)
	is.Equal(allTags[0].Name, "latest")

	// Deleting a missing tag is not an error
	is.NoErr(chky.DeleteTag(ctx, &chunky.DeleteTag{Repo: host, Tag: "hello--pr-42"}))

	// A tag can't name anything outside tags/
	for _, tag := range []string{"", ".", "..", "../commits"} {
		is.True(chky.DeleteTag(ctx, &chunky.DeleteTag{Repo: host, Tag: tag}) != nil)
	}
	_, err = os.Stat(filepath.Join(hostDir, "commits"))
	is.NoErr(err)
}

func TestUploadDedupAndRename(t *testing.T) {
	is := is.New(t)
	hostDir := t.TempDir()
	host := openLocal(t, hostDir)

	_, err := deploy(t, host, &chunky.Upload{From: tree("a", "b")})
	is.NoErr(err)
	is.Equal(readLatest(t, host), map[string]string{"a.txt": "a", "b.txt": "b"})
	is.Equal(countObjects(t, hostDir), 2)

	// Only changed file adds an object
	_, err = deploy(t, host, &chunky.Upload{From: tree("a", "b2")})
	is.NoErr(err)
	is.Equal(readLatest(t, host), map[string]string{"a.txt": "a", "b.txt": "b2"})
	is.Equal(countObjects(t, hostDir), 3)

	// Nothing changed -> 0 new objects
	_, err = deploy(t, host, &chunky.Upload{From: tree("a", "b2")})
	is.NoErr(err)
	is.Equal(countObjects(t, hostDir), 3)

	// Renaming and duplicating existing content -> 0 new objects
	renamed := virt.Tree{
		"dir/renamed-a.txt": &virt.File{Data: []byte("a"), Mode: 0755},
		"copy-of-b.txt":     &virt.File{Data: []byte("b2"), Mode: 0644},
		"second-a.txt":      &virt.File{Data: []byte("a"), Mode: 0644},
	}
	_, err = deploy(t, host, &chunky.Upload{From: renamed})
	is.NoErr(err)
	is.Equal(countObjects(t, hostDir), 3)

	outDir := t.TempDir()
	is.NoErr(chunky.New(logs.Discard()).Download(context.Background(), &chunky.Download{
		From:     host,
		To:       virt.OS(outDir),
		Revision: "latest",
	}))
	data, err := os.ReadFile(filepath.Join(outDir, "dir", "renamed-a.txt"))
	is.NoErr(err)
	is.Equal(string(data), "a")
	stat, err := os.Stat(filepath.Join(outDir, "dir", "renamed-a.txt"))
	is.NoErr(err)
	is.Equal(stat.Mode().Perm(), fs.FileMode(0755))
}

func TestLargeFileChunkDedup(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	hostDir := t.TempDir()
	host := openLocal(t, hostDir)

	rng := rand.New(rand.NewSource(42))
	blob := make([]byte, 4*mib)
	_, err := rng.Read(blob)
	is.NoErr(err)

	_, err = deploy(t, host, &chunky.Upload{
		From: virt.Tree{"app.bin": &virt.File{Data: blob, Mode: 0755}},
	})
	is.NoErr(err)
	initialObjects := countObjects(t, hostDir)
	is.True(initialObjects > 5)

	// Mutate a small slice near the end of the 4 MiB file: only 1-2 chunks should be new.
	modified := append([]byte(nil), blob...)
	copy(modified[len(modified)-1024:], bytes.Repeat([]byte{0xFF}, 1024))

	rev2, err := deploy(t, host, &chunky.Upload{
		From: virt.Tree{"app.bin": &virt.File{Data: modified, Mode: 0755}},
	})
	is.NoErr(err)
	afterObjects := countObjects(t, hostDir)
	added := afterObjects - initialObjects
	is.True(added >= 1 && added <= 3)

	outDir := t.TempDir()
	is.NoErr(chunky.New(logs.Discard()).Download(ctx, &chunky.Download{
		From:     host,
		To:       virt.OS(outDir),
		Revision: rev2,
	}))
	got, err := os.ReadFile(filepath.Join(outDir, "app.bin"))
	is.NoErr(err)
	is.Equal(got, modified)
}

func TestGC(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	chky := chunky.New(logs.Discard())
	hostDir := t.TempDir()
	host := openLocal(t, hostDir)

	// Upload 4 versions, tagging v1, v2, v3, v4 in app tag
	c1, err := deploy(t, host, &chunky.Upload{From: tree("shared", "v1"), Tags: []string{"app"}})
	is.NoErr(err)
	c2, err := deploy(t, host, &chunky.Upload{From: tree("shared", "v2"), Tags: []string{"app"}})
	is.NoErr(err)
	c3, err := deploy(t, host, &chunky.Upload{From: tree("shared", "v3"), Tags: []string{"app"}})
	is.NoErr(err)
	c4, err := deploy(t, host, &chunky.Upload{From: tree("shared", "v4"), Tags: []string{"app"}})
	is.NoErr(err)
	is.Equal(countObjects(t, hostDir), 5) // shared + v1..v4

	// With default 1h grace, nothing newly written is removed.
	res, err := chky.GC(ctx, &chunky.GC{Repo: host, Keep: 2})
	is.NoErr(err)
	is.Equal(res.RemovedCommits, 0)
	is.Equal(res.RemovedObjects, 0)

	// With 0 grace and Keep=2 (+ ExtraCommits=[c1]), only c2 and its unique object (v2) are removed.
	zero := time.Duration(0)
	res, err = chky.GC(ctx, &chunky.GC{Repo: host, Keep: 2, Grace: &zero, ExtraCommits: []string{c1}})
	is.NoErr(err)
	is.Equal(res.RemovedCommits, 1)
	is.Equal(res.RemovedObjects, 1)
	is.True(res.ReclaimedBytes > 0)
	is.Equal(countObjects(t, hostDir), 4) // shared, v1, v3, v4

	// c2 is gone; c1, c3, c4 all still download cleanly.
	_, err = chky.FindCommit(ctx, &chunky.FindCommit{Repo: host, Revision: c2})
	is.True(errors.Is(err, fs.ErrNotExist))
	for _, rev := range []string{c1, c3, c4} {
		outDir := t.TempDir()
		is.NoErr(chky.Download(ctx, &chunky.Download{From: host, To: virt.OS(outDir), Revision: rev}))
	}
}

func TestUnsupportedFormat(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	chky := chunky.New(logs.Discard())

	legacyDir := t.TempDir()
	is.NoErr(os.MkdirAll(filepath.Join(legacyDir, "packs"), 0755))
	host := openLocal(t, legacyDir)

	_, err := chky.Upload(ctx, &chunky.Upload{From: tree("a", "b"), To: host})
	is.True(errors.Is(err, chunky.ErrUnsupportedFormat))

	_, err = chky.FindCommit(ctx, &chunky.FindCommit{Repo: host, Revision: "latest"})
	is.True(errors.Is(err, chunky.ErrUnsupportedFormat))
}

func BenchmarkMultiFileUploadDownload(b *testing.B) {
	ctx := context.Background()
	chky := chunky.New(logs.Discard())

	srcDir := b.TempDir()
	for i := range 500 {
		dir := filepath.Join(srcDir, fmt.Sprintf("pkg%02d", i%20))
		if err := os.MkdirAll(dir, 0755); err != nil {
			b.Fatal(err)
		}
		content := fmt.Appendf(nil, "file-%04d: %s\n", i, strings.Repeat("hello chunky world ", 200))
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%04d.js", i)), content, 0644); err != nil {
			b.Fatal(err)
		}
	}

	repo := openLocal(b, b.TempDir())
	if _, err := chky.Upload(ctx, &chunky.Upload{From: virt.OS(srcDir), To: repo}); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		// Mutate 2 files, upload, and materialize
		if err := os.WriteFile(filepath.Join(srcDir, "pkg00", "f0000.js"), fmt.Appendf(nil, "changed-%d", time.Now().UnixNano()), 0644); err != nil {
			b.Fatal(err)
		}
		rev, err := chky.Upload(ctx, &chunky.Upload{From: virt.OS(srcDir), To: repo})
		if err != nil {
			b.Fatal(err)
		}
		if err := chky.Download(ctx, &chunky.Download{From: repo, To: virt.OS(b.TempDir()), Revision: rev}); err != nil {
			b.Fatal(err)
		}
	}
}

func TestDownloadNewDir(t *testing.T) {
	is := is.New(t)
	chky := chunky.New(logs.Default())
	ctx := context.Background()

	from := virt.Tree{
		"go.mod":  &virt.File{Data: []byte("module app"), Mode: 0644},
		"main.go": &virt.File{Data: []byte("package main"), Mode: 0644},
	}
	to := openLocal(t, t.TempDir())
	_, err := chky.Upload(ctx, &chunky.Upload{From: from, To: to})
	is.NoErr(err)

	// Files only at the root, into a directory that doesn't exist yet
	dir := filepath.Join(t.TempDir(), "deploys", "src")
	err = chky.Download(ctx, &chunky.Download{
		From:     to,
		To:       virt.OS(dir),
		Revision: "latest",
	})
	is.NoErr(err)

	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	is.NoErr(err)
	is.Equal(string(data), "module app")
	data, err = os.ReadFile(filepath.Join(dir, "main.go"))
	is.NoErr(err)
	is.Equal(string(data), "package main")
}
