# Chunky

[![Go Reference](https://pkg.go.dev/badge/github.com/matthewmueller/chunky.svg)](https://pkg.go.dev/github.com/matthewmueller/chunky)

Chunky uploads directories to remote servers and keeps every version, like rsync with history. Content-addressed objects and FastCDC chunking send only changed files and chunks, deduplicate renames and copies, and keep checkouts streaming with low memory.

![Chunky](https://github.com/user-attachments/assets/eb0c85c0-4c15-4032-b656-bcc48eaa01d2)

## Install

```sh
go install github.com/matthewmueller/chunky/cmd/chunky@latest
```

## Example

Upload the current directory to a repository over SFTP or HTTP:

```sh
chunky upload . vagrant@127.0.0.1:2222/my-repo
```

List the versions, tag one, download it, and garbage collect old commits:

```sh
$ chunky list vagrant@127.0.0.1:2222/my-repo
3LJWjx7QYf2ZE6we2JDLvtqilJy [latest] 69kB matt 3 minutes ago
3LJWixXt1Zjt16Y3yVkgvXMqBLI          68kB matt 1 hour ago

$ chunky tag --revision 3LJWixXt1Zjt16Y3yVkgvXMqBLI vagrant@127.0.0.1:2222/my-repo v0.0.1
$ chunky download --revision v0.0.1 vagrant@127.0.0.1:2222/my-repo my-repo-v1
$ chunky gc vagrant@127.0.0.1:2222/my-repo
```

## CLI Reference

```
Usage:
  $ chunky [flags] [command]

Commands:
  cat       show a file
  create    create a new repository
  download  download a directory from a repository
  gc        remove unreferenced commits and objects
  list      list uploads to a repository
  show      show a revision
  tag       tag a commit
  tags      list tags
  upload    upload a directory to a repository

Advanced Commands:
  cat-commit   show a commit
  cat-tag      show a tag
```

A tag keeps its history: each `chunky tag` or `chunky upload --tags` appends the commit, when it was tagged and who tagged it, so a tag doubles as a release log. `latest` only names the newest upload. `chunky cat-tag` prints it, and `ListTags` returns it as `Tag.History`.

`chunky gc` keeps the newest 10 commits per tag (configurable with `--keep`) and removes unreferenced commits and objects older than 1 hour (`--grace`).

## API Reference

Upload and download with any repository:

```go
chky := chunky.New(logs.Default())
repo, err := local.Open("/var/lib/my-repo")
if err != nil {
	return err
}
defer repo.Close()

revision, err := chky.Upload(ctx, &chunky.Upload{
	From: virt.OS("."),
	To:   repo,
})

err = chky.Download(ctx, &chunky.Download{
	From:     repo,
	To:       virt.OS("my-repo-v1"),
	Revision: revision,
})
```

### Repositories

- `repos/local`: a local directory confined with `os.Root`
- `repos/http`: a repository served over HTTP (`Handler`) or any byte stream (`ServeStream` / `DialStream`)
- `repos/sftp`: a directory on a remote machine over SFTP

Serve a repository over HTTP. `Handler` doesn't authenticate requests, so put your own auth and TLS in front of it:

```go
repo, err := local.Open("/var/lib/my-repo")
http.Handle("/repo/", http.StripPrefix("/repo", http_repo.Handler(repo)))

// On the client
remote := http_repo.New("https://example.com/repo")
```

Or serve and dial the same HTTP protocol over a single byte stream (such as an SSH session's stdin and stdout):

```go
// On the host
http_repo.ServeStream(ctx, repo, os.Stdin, os.Stdout)

// On the client
remote := http_repo.DialStream(dialSSH)
defer remote.Close()
```

New backends implement `repos.Repo`:

```go
type Repo interface {
	Open(ctx context.Context, path string) (io.ReadCloser, error)
	Write(ctx context.Context, path string, r io.Reader) error
	Stat(ctx context.Context, path string) (fs.FileInfo, error)
	ReadDir(ctx context.Context, dir string) ([]fs.DirEntry, error)
	Remove(ctx context.Context, path string) error
	Close() error
}
```

## Development

```sh
git clone https://github.com/matthewmueller/chunky
cd chunky
make test
```
