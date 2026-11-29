package chunky

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/matthewmueller/chunky/internal/commits"
	"github.com/matthewmueller/chunky/internal/rate"
	"github.com/matthewmueller/chunky/repos"
	"github.com/matthewmueller/logs"
)

type Cat struct {
	From     repos.Repo
	To       io.Writer
	Revision string
	Path     string

	// LimitDownload is the maximum download speed per second (default: unlimited)
	LimitDownload string
	limitDownload int
}

func (in *Cat) validate() (err error) {
	if in.From == nil {
		err = errors.Join(err, errors.New("missing 'from' repository"))
	}
	if in.To == nil {
		err = errors.Join(err, errors.New("missing 'to'"))
	}
	if in.Revision == "" {
		err = errors.Join(err, errors.New("missing 'revision'"))
	}
	if in.Path == "" {
		err = errors.Join(err, errors.New("missing 'path'"))
	}
	if in.LimitDownload != "" {
		v, err2 := humanize.ParseBytes(in.LimitDownload)
		if err2 != nil {
			err = errors.Join(err, errors.New("invalid limit download"))
		} else {
			in.limitDownload = int(v)
		}
	} else {
		in.limitDownload = 0
	}
	return err
}

// Cat streams a single file's contents from a revision to To.
func (c *Client) Cat(ctx context.Context, in *Cat) error {
	if err := in.validate(); err != nil {
		return err
	}
	log := logs.Scope(c.log)
	now := time.Now()

	commit, err := commits.Read(ctx, in.From, in.Revision)
	if err != nil {
		return fmt.Errorf("cat: unable to load commit %q: %w", in.Revision, err)
	}
	cf, ok := commit.File(in.Path)
	if !ok {
		return fmt.Errorf("cat: file %q not found in revision %q: %w", in.Path, in.Revision, fs.ErrNotExist)
	}
	if err := streamFile(ctx, in.From, in.To, cf, rate.New(in.limitDownload)); err != nil {
		return err
	}
	log.Debug("cat file",
		slog.String("commit", commit.ID()),
		slog.String("path", in.Path),
		slog.Int64("size", cf.Size),
		slog.Int("objects", len(cf.ObjectHashes())),
		slog.Duration("in", time.Since(now)),
	)
	return nil
}
