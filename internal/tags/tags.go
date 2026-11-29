package tags

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/matthewmueller/chunky/internal/timeid"
	"github.com/matthewmueller/chunky/repos"
	"github.com/segmentio/ksuid"
)

// Tag lists every commit it has named, oldest first.
type Tag struct {
	Name    string
	History []*Tagged
}

// Tagged is one entry in a tag's history, stored as a line of JSON. New fields
// can be added without breaking older readers, which ignore them. Bare commit
// ids, written before tags recorded their history, take At from when the
// commit was created and have an empty User.
type Tagged struct {
	Commit string    `json:"commit"`
	At     time.Time `json:"at"`
	User   string    `json:"user"`
}

func (t *Tag) Newest() string {
	return t.History[len(t.History)-1].Commit
}

// Read reads a tag by name.
func Read(ctx context.Context, repo repos.Repo, name string) (*Tag, error) {
	data, err := repos.ReadFile(ctx, repo, path.Join("tags", name))
	if err != nil {
		return nil, err
	}
	tag := &Tag{Name: name}
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		entry := &Tagged{Commit: line, At: createdAt(line)}
		if strings.HasPrefix(line, "{") {
			if err := json.Unmarshal([]byte(line), entry); err != nil {
				return nil, fmt.Errorf("tags: invalid entry in tag %q: %w", name, err)
			}
		}
		tag.History = append(tag.History, entry)
	}
	return tag, nil
}

func createdAt(id string) time.Time {
	if k, err := ksuid.Parse(id); err == nil {
		return k.Time().UTC()
	}
	if t, err := timeid.Decode(id); err == nil {
		return t
	}
	return time.Time{}
}

// Append appends an entry to a tag's history, creating the tag if it doesn't
// exist. Existing lines are kept byte for byte so unknown fields survive.
func Append(ctx context.Context, repo repos.Repo, name string, entry *Tagged) error {
	fpath := path.Join("tags", name)
	var data []byte
	existing, err := repos.ReadFile(ctx, repo, fpath)
	if nil == err {
		data = existing
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("tags: unable to read tag %q: %w", name, err)
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	line, err := encode(entry)
	if err != nil {
		return fmt.Errorf("tags: unable to encode entry for tag %q: %w", name, err)
	}
	return repos.WriteFile(ctx, repo, fpath, append(data, line...))
}

// Set replaces a tag's history with a single entry.
func Set(ctx context.Context, repo repos.Repo, name string, entry *Tagged) error {
	line, err := encode(entry)
	if err != nil {
		return fmt.Errorf("tags: unable to encode entry for tag %q: %w", name, err)
	}
	return repos.WriteFile(ctx, repo, path.Join("tags", name), line)
}

func encode(entry *Tagged) ([]byte, error) {
	line, err := json.Marshal(&Tagged{
		Commit: entry.Commit,
		At:     entry.At.UTC().Truncate(time.Second),
		User:   entry.User,
	})
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// ReadAll reads all tags sorted by name.
func ReadAll(ctx context.Context, repo repos.Repo) (tags []*Tag, err error) {
	des, err := repo.ReadDir(ctx, "tags")
	if err != nil {
		return nil, fmt.Errorf("tags: unable to read tags directory: %w", err)
	}
	for _, de := range des {
		if de.IsDir() {
			continue
		}
		tag, err := Read(ctx, repo, de.Name())
		if err != nil {
			return nil, fmt.Errorf("tags: unable to read tag %q: %w", de.Name(), err)
		}
		tags = append(tags, tag)
	}
	sort.Slice(tags, func(i, j int) bool {
		return tags[i].Name < tags[j].Name
	})
	return tags, nil
}

// ReadMap maps commit IDs to the tags whose newest entry names them.
func ReadMap(ctx context.Context, repo repos.Repo) (map[string][]*Tag, error) {
	allTags, err := ReadAll(ctx, repo)
	if err != nil {
		return nil, err
	}
	m := map[string][]*Tag{}
	for _, tag := range allTags {
		if len(tag.History) == 0 {
			continue
		}
		commit := tag.Newest()
		m[commit] = append(m[commit], tag)
	}
	return m, nil
}
