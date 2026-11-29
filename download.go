package chunky

import (
	"context"
	"errors"
	"runtime"

	"github.com/dustin/go-humanize"
	"github.com/matthewmueller/chunky/internal/downloads"
	"github.com/matthewmueller/chunky/internal/rate"
	"github.com/matthewmueller/chunky/repos"
)

type Download struct {
	From     repos.Repo
	To       repos.FS
	Revision string

	// LimitDownload is the maximum download speed per second (default: unlimited)
	LimitDownload string
	limitDownload int

	// Concurrency is the number of packs to download concurrently, each
	// holding about a pack in memory (default: num cpus)
	Concurrency *int
	concurrency int
}

func (in *Download) validate() (err error) {
	// Required fields
	if in.From == nil {
		err = errors.Join(err, errors.New("missing 'from' repository"))
	}
	if in.To == nil {
		err = errors.Join(err, errors.New("missing 'to' writable filesystem"))
	}
	if in.Revision == "" {
		err = errors.Join(err, errors.New("missing 'revision'"))
	}

	if in.LimitDownload != "" {
		limitDownload, err2 := humanize.ParseBytes(in.LimitDownload)
		if err2 != nil {
			err = errors.Join(err, errors.New("invalid limit download"))
		} else {
			in.limitDownload = int(limitDownload)
		}
	} else {
		in.limitDownload = 0
	}

	// Set the concurrency if provided
	if in.Concurrency != nil {
		in.concurrency = *in.Concurrency
		// Disallow "unlimited" concurrency for now
		if in.concurrency <= 0 {
			err = errors.Join(err, errors.New("invalid concurrency"))
		}
	} else {
		// Unpacking is what takes the time, and it's bound by the cpus
		in.concurrency = runtime.NumCPU()
	}

	return err
}

// Download a directory from a repository at a specific revision
func (c *Client) Download(ctx context.Context, in *Download) error {
	if err := in.validate(); err != nil {
		return err
	}

	downloader := downloads.New(c.log, in.concurrency)
	downloader.Limiter = rate.New(in.limitDownload)

	// Download the repo
	return downloader.Download(ctx, in.From, in.Revision, in.To)
}
