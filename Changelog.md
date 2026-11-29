# 0.9.1 / 2026-11-29

- fix: downloading into a directory that doesn't exist yet creates it, even when every file is at the root. 0.9.0 failed with `unable to create file "go.mod": ... no such file or directory`

# 0.9.0 / 2026-11-29

- add: content-addressed object storage (`objects/<h[0:2]>/<h[2:]>`) with selective zstd compression, rename/duplicate deduplication, and FastCDC chunk deduplication (`64KiB–512KiB`) for files larger than `MaxChunkSize`
- add: `Client.GC` and `chunky gc` to sweep unreferenced commits, objects, and staging files older than `--grace` (default `1h`) while keeping the newest `--keep` commits per tag (default `10`)
- add: `http.DialStream` and `http.ServeStream` to run the 2-RTT streaming HTTP upload protocol (`POST /v1/plan` + `POST /v1/push`) over a single byte stream such as an SSH session, plus `http://` and `https://` URL support in the CLI
- add: `os.Root` confinement and atomic temp+rename writes in `repos/local` (`local.Open(dir)`)
- fix: symlinks are stored inline via `Readlink` without opening their targets, so dangling and directory symlinks upload cleanly
- fix: parallel file scanning with pooled buffers and streaming low-memory zstd downloads eliminate multi-hundred-MB heap spikes during uploads and checkouts
- **BREAKING:** new repository format (`format: 2`) replaces `packs/` (`zstd(gob)`) with `objects/` and `zstd(json)` commits without `PackId`. Opening a legacy v0.8 repository returns `chunky.ErrUnsupportedFormat`
- **BREAKING:** `repos.Repo` is now a streaming, context-aware interface (`Open`, `Write`, `Stat`, `ReadDir`, `Remove`, `Close`), replacing `Upload`, `Download`, `RemoveAll`, `*virt.File`, and `Chunky-Mode`
- **BREAKING:** `local.New(virt.FS)` is replaced by `local.Open(dir string) (*Repo, error)`
- **BREAKING:** HTTP protocol replaces `Chunky-Mode` / `GET /?index` with `POST /v1/plan` and streaming `POST /v1/push`
- **BREAKING:** remove `Upload.MaxPackSize`, `Download.MaxCacheSize`, `Cat.MaxCacheSize`, `DefaultMaxCacheSize`, and `chunky cat-pack`
- **BREAKING:** requires Go 1.26

# 0.8.1 / 2026-11-14

- add support for deleting tags

# 0.8.0 / 2026-11-14

- tags record when and by whom each commit was tagged, so a tag doubles as a release history
- `chunky tags` shows when each tag was last tagged
- `TagRevision.User` and `Upload.User` default to the current user's full name
- **BREAKING:** tags are stored as JSON lines, e.g. `{"commit":"3M7a…","at":"2026-11-14T18:02:11Z","user":"Alice"}`. Uploads will fail if an older chunky client is trying to upload to a newer repo.
- **BREAKING:** `Upload` appends to its `Tags` instead of replacing them
- **BREAKING:** `Tag.Commits []string` is now `Tag.History []*Tagged`, with `Commit`, `At` and `User`

# 0.7.0 / 2026-10-31

- simplify and remove code
- fix: `download`, `show` and `FindCommit` failed for tags made with `chunky tag`
- fix: `list` and `tags` say when the repository doesn't exist
- **BREAKING:** remove the local upload cache: `Upload.Cache`, `chunky cache-prune` and `chunky cache-size`. Uploads now read the newest commit of each of the repository's tags, including `latest`, and only send files those commits don't contain. Nothing is stored locally, so `~/Library/Caches/chunky` can be deleted
- **BREAKING:** remove uploading over one-way streams: `repos/stream`, `chky.Receive`, `ErrStale`, `repos.Writer` and `chunky upload -`. A stream can't read the repository, so its cache went stale whenever you streamed to more than one repository. Upload over SFTP instead, e.g. `chunky upload . user@host:22/my-repo`
- **BREAKING:** remove `Upload.Base` and `chunky upload --base`
- **BREAKING:** `Upload.To` is a `repos.Repo` again
- **BREAKING:** `FindCommit` takes a `*FindCommit` again, like the other `Client` methods: `chky.FindCommit(ctx, &chunky.FindCommit{Repo: repo, Revision: "latest"})`

# 0.6.0 / 2026-10-28

- add: uploading over a one-way pipe like SSH stdin. `Upload` to `stream.New(w)`, then `chky.Receive(ctx, r, repo)` on the other end, which returns `ErrStale` when the upload references a pack the repository doesn't have
- add: `chunky upload <dir> -` streams an upload to stdout, and `chunky upload - <repo>` receives one from stdin, e.g. `chunky upload . - --base host/my-repo | ssh host chunky upload - my-repo`
- add: `Upload.Base` and `chunky upload --base <repo>` to skip the files of a commit the repository already has, when it can't be read
- add: `repos.Writer`, a write-only repository that `repos.Repo` embeds
- fix: syncing the upload cache stopped at the first cached commit, so it missed newer commits and never pruned deleted ones
- fix: the CLI logs to stderr instead of stdout
- fix: `FindCommit` wraps `fs.ErrNotExist` when a revision doesn't exist
- **BREAKING:** `FindCommit` takes the repository and revision as arguments: `chky.FindCommit(ctx, repo, "latest")`
- **BREAKING:** `Upload.To` is now a `repos.Writer`. Every `repos.Repo` still works, but code that reads the field back as a `repos.Repo` needs a type assertion

# 0.5.0 / 2026-10-25

- BREAKING: `http.New` now only takes the repo url. Set `repo.Client` to use a custom `http.Client`

# 0.4.0 / 2026-10-25

- add an HTTP repo for uploading and downloading over HTTP

# 0.3.0 / 2025-08-26

- switch from walking to readdir to speed up sftp operations
- more graceful handling of old commits
- simplify the Repo interface

# 0.2.6 / 2025-08-18

- generate ksuids for new revisions and return the revision from the upload

# 0.2.5 / 2025-08-10

- add support for uploading specific subpaths

# 0.2.4 / 2025-08-09

- add some sftp tests
- ensure hashing takes into account file mode and size. modernize syntax

# 0.2.3 / 2025-08-06

- expose defaults concurrency and max chunk size
- reduce interface size for upload to read-only functions

# 0.2.2 / 2025-08-04

- preserve symlinks
- bump cli

# 0.2.1 / 2025-01-12

- add logging with log level flag
- configurable concurrency limits

# 0.2.0 / 2025-01-11

- add support for upload/download limits,
- improve download throughput with singleflight
- BREAKING: switch revision arg to flag and default to latest
- support chunking large files into multiple packs
- BREAKING: remove unnecessary readfile hook

# 0.1.3 / 2024-12-31

- ensure chunky works without cgo
- switch to a channel-based implementation
- consolidate and alias virt into repos

# 0.1.2 / 2024-12-26

- expose TagRevision method
- remove old code and formatting
- store tag history
- support programmatically listing tags

# 0.1.1 / 2024-11-17

- add support for specifying your own ignore and readfile functions in the uploader

# 0.1.0 / 2024-11-16

- add FindCommit
- Fix chunking algorithm
- Add checksum on unpacked data

# 0.0.9 / 2024-11-13

- improve programmatic interfaces
- go back to native ssh since that's faster
- internalize cache

# 0.0.8 / 2024-11-10

- support ssh remotes that don't include port
- support downloading from one remote location to another
- expose a public api
- create chunky client with upload and download.
- make the cache more generic

# 0.0.7 / 2024-11-10

- support using the underlying ssh cli for sftp

# 0.0.6 / 2024-11-10

- use external prompter
- remove cached files that have a different gob format

# 0.0.5 / 2024-11-04

- .gitignore -> .chunkyignore
- add a license and readme
- mark cat-\* and clean command as advanced

# 0.0.4 / 2024-11-04

- add tools for introspection
- simplify packfile using gob
- change commit codec to gob

# 0.0.3 / 2024-11-04

- add some color
- fix new cache bug
- support sync
- make prompt overridable
- remove unused code

# 0.0.2 / 2024-11-04

- pack system working
- support packing commits and compression
- added tagging, sftp support

# 0.0.1 / 2024-11-02

- initial commit
