package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/livebud/cli"
	"github.com/matthewmueller/chunky"
	"github.com/matthewmueller/chunky/internal/humanize"
)

type GC struct {
	Repo  string
	Keep  int
	Grace time.Duration
}

func (g *GC) command(cli cli.Command) cli.Command {
	cmd := cli.Command("gc", "remove unreferenced commits and objects")
	cmd.Arg("repo", "repository to garbage collect").String(&g.Repo)
	cmd.Flag("keep", "newest commits to keep per tag").Int(&g.Keep).Default(chunky.DefaultGCKeep)
	cmd.Flag("grace", "minimum age before removing unreferenced files").Duration(&g.Grace).Default(chunky.DefaultGCGrace)
	return cmd
}

func (c *CLI) GC(ctx context.Context, in *GC) error {
	repo, err := c.loadRepo(in.Repo)
	if err != nil {
		return err
	}
	defer repo.Close()

	grace := in.Grace
	res, err := c.chunky.GC(ctx, &chunky.GC{
		Repo:  repo,
		Keep:  in.Keep,
		Grace: &grace,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Stdout, "removed %d commits, %d objects (%s reclaimed)\n",
		res.RemovedCommits, res.RemovedObjects, humanize.Bytes(uint64(res.ReclaimedBytes)))
	return nil
}
