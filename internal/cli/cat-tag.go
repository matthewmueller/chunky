package cli

import (
	"context"
	"fmt"
	"path"

	"github.com/livebud/cli"
	"github.com/matthewmueller/chunky/repos"
)

type CatTag struct {
	Repo string
	Tag  string
}

func (c *CatTag) command(cli cli.Command) cli.Command {
	cmd := cli.Command("cat-tag", "show a tag").Advanced()
	cmd.Arg("repo", "repository to show").String(&c.Repo)
	cmd.Arg("tag", "tag to show").String(&c.Tag)
	return cmd
}

func (c *CLI) CatTag(ctx context.Context, in *CatTag) error {
	repo, err := c.loadRepo(in.Repo)
	if err != nil {
		return err
	}
	defer repo.Close()

	data, err := repos.ReadFile(ctx, repo, path.Join("tags", in.Tag))
	if err != nil {
		return err
	}

	fmt.Fprintln(c.Stdout, string(data))
	return nil
}
