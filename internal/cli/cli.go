package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/livebud/cli"
	"github.com/livebud/color"
	"github.com/matthewmueller/chunky"
	"github.com/matthewmueller/chunky/internal/commits"
	"github.com/matthewmueller/chunky/internal/humanize"
	"github.com/matthewmueller/chunky/internal/tags"
	"github.com/matthewmueller/chunky/repos"
	http_repo "github.com/matthewmueller/chunky/repos/http"
	"github.com/matthewmueller/chunky/repos/local"
	"github.com/matthewmueller/chunky/repos/sftp"
	"github.com/matthewmueller/logs"
	"github.com/matthewmueller/prompter"
	"github.com/matthewmueller/virt"
)

func Run() int {
	cli := Default()
	ctx := context.Background()
	err := cli.Parse(ctx, os.Args[1:]...)
	if err != nil {
		logs.ErrorContext(ctx, err.Error())
		return 1
	}
	return 0
}

func Default() *CLI {
	return &CLI{
		os.Stdout,
		os.Stderr,
		".",
		prompter.Default(),
		color.Default(),
		"info",
		nil,
		nil,
	}
}

type CLI struct {
	Stdout io.Writer
	Stderr io.Writer
	Dir    string
	Prompt *prompter.Prompt
	Color  color.Writer

	// global flag
	logLevel string

	// Set after parsing
	log    *slog.Logger
	chunky *chunky.Client
}

func (c *CLI) loadRepo(repoPath string) (repos.Repo, error) {
	u, err := repos.Parse(repoPath)
	if err != nil {
		return nil, fmt.Errorf("cli: parsing repo path: %w", err)
	}
	switch u.Scheme {
	case "file":
		return local.Open(u.Path)
	case "http", "https":
		return http_repo.New(u.String()), nil
	case "sftp", "ssh":
		return sftp.Dial(u)
	default:
		return nil, fmt.Errorf("cli: unsupported repo scheme: %s", u.Scheme)
	}
}

func (c *CLI) loadFS(fsPath string) (repos.FS, error) {
	u, err := repos.Parse(fsPath)
	if err != nil {
		return nil, fmt.Errorf("cli: parsing path: %w", err)
	}
	switch u.Scheme {
	case "file":
		if filepath.IsAbs(u.Path) {
			return virt.OS(u.Path), nil
		}
		return virt.OS(filepath.Join(c.Dir, u.Path)), nil
	default:
		return nil, fmt.Errorf("cli: unsupported filesystem scheme: %s", u.Scheme)
	}
}

func formatTags(tags []*tags.Tag) string {
	if len(tags) == 0 {
		return ""
	}
	tagNames := make([]string, len(tags))
	for i, tag := range tags {
		tagNames[i] = tag.Name
	}
	return "[" + strings.Join(tagNames, ", ") + "]"
}

func formatCommit(writer io.Writer, color color.Writer, commit *commits.Commit, tagMap map[string][]*tags.Tag) {
	commitId := commit.ID()
	relTime := humanize.Time(commit.CreatedAt())
	tags := tagMap[commitId]
	size := humanize.Bytes(commit.Size())
	writer.Write(fmt.Appendf(nil, "%s\t%s\t%s\t%s\t%+v\n", color.Green(commitId), color.Green(formatTags(tags)), size, commit.User(), color.Dim(relTime)))
}

func formatTag(writer io.Writer, color color.Writer, tag *tags.Tag) {
	b := new(bytes.Buffer)
	b.WriteString(color.Green(tag.Name))
	if len(tag.History) == 0 {
		writer.Write(b.Bytes())
		return
	}

	b.WriteString("\t")
	b.WriteString(color.Dim(humanize.Time(tag.History[len(tag.History)-1].At)))

	b.WriteString("\t[")
	history := tag.History
	if len(tag.History) > 5 {
		history = tag.History[len(tag.History)-5:]
	}
	last := len(history) - 1
	for i := last; i >= 0; i-- {
		commitId := history[i].Commit
		if i == last {
			b.WriteString(commitId)
		} else {
			b.WriteString(", ")
			b.WriteString(color.Dim(commitId))
		}
	}
	if len(tag.History) > 5 {
		b.WriteString(", ")
		b.WriteString(color.Dim("..."))
	}
	b.WriteString("]")
	b.WriteByte('\n')
	writer.Write(b.Bytes())
}

func (c *CLI) logger(logLevel string) (*slog.Logger, error) {
	level, err := logs.ParseLevel(logLevel)
	if err != nil {
		return nil, fmt.Errorf("cli: parsing log level: %w", err)
	}
	log := logs.New(logs.Filter(level, logs.Console(c.Stderr)))
	return log, nil
}

func (c *CLI) wrap(fn func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) (err error) {
		c.log, err = c.logger(c.logLevel)
		if err != nil {
			return err
		}
		c.chunky = chunky.New(c.log)
		return fn(ctx)
	}
}

func (c *CLI) Parse(ctx context.Context, args ...string) error {
	cli := cli.New("chunky", "efficiently store versioned data")
	cli.Flag("log", "log configures the log level").Enum(&c.logLevel, "debug", "info", "warn", "error").Default("info")

	{ // create <repo>
		in := &Create{}
		cmd := in.command(cli)
		cmd.Run(c.wrap(func(ctx context.Context) error {
			return c.Create(ctx, in)
		}))
	}

	{ // upload [--tag=<tag>] <from> <to>
		in := &Upload{}
		cmd := in.command(cli)
		cmd.Run(c.wrap(func(ctx context.Context) error {
			return c.Upload(ctx, in)
		}))
	}

	{ // download <from> <to>
		in := &Download{}
		cmd := in.command(cli)
		cmd.Run(c.wrap(func(ctx context.Context) error {
			return c.Download(ctx, in)
		}))
	}

	{ // list <repo>
		in := &List{}
		cmd := in.command(cli)
		cmd.Run(c.wrap(func(ctx context.Context) error {
			return c.List(ctx, in)
		}))
	}

	{ // show <repo>
		in := &Show{}
		cmd := in.command(cli)
		cmd.Run(c.wrap(func(ctx context.Context) error {
			return c.Show(ctx, in)
		}))
	}

	{ // cat <repo> <path>
		in := &Cat{}
		cmd := in.command(cli)
		cmd.Run(c.wrap(func(ctx context.Context) error {
			return c.Cat(ctx, in)
		}))
	}

	{ // gc <repo>
		in := &GC{}
		cmd := in.command(cli)
		cmd.Run(c.wrap(func(ctx context.Context) error {
			return c.GC(ctx, in)
		}))
	}

	{ // cat-commit <repo>
		in := &CatCommit{}
		cmd := in.command(cli)
		cmd.Run(c.wrap(func(ctx context.Context) error {
			return c.CatCommit(ctx, in)
		}))
	}

	{ // cat-tag <repo> <tag>
		in := &CatTag{}
		cmd := in.command(cli)
		cmd.Run(c.wrap(func(ctx context.Context) error {
			return c.CatTag(ctx, in)
		}))
	}

	{ // tag <repo> <tag>
		in := &Tag{}
		cmd := in.command(cli)
		cmd.Run(c.wrap(func(ctx context.Context) error {
			return c.Tag(ctx, in)
		}))
	}

	{ // tags <repo>
		in := &Tags{}
		cmd := in.command(cli)
		cmd.Run(c.wrap(func(ctx context.Context) error {
			return c.Tags(ctx, in)
		}))
	}

	return cli.Parse(ctx, args...)
}
