package main

import (
	"context"
	"errors"
	"regexp"
	"strings"
)

// Search changes a string in every file of a branch, or removes the lines that
// contain it.
type Search struct {
	Find    string `json:"find"`
	Replace string `json:"replace"`
	Remove  bool   `json:"remove"`
	Files   string `json:"files"` // patterns separated by commas; empty means all
}

// fileFilter compiles patterns such as "*.gradle, docs/, app/**/*.xml". One
// without a slash matches the file name in any folder.
func fileFilter(patterns string) (func(path string) bool, error) {
	var alternatives []string
	for _, p := range strings.Split(patterns, ",") {
		p = strings.TrimPrefix(strings.TrimSpace(p), "./")
		if p == "" {
			continue
		}
		prefix := ""
		if !strings.Contains(p, "/") {
			prefix = "(?:.*/)?"
		}
		if strings.HasSuffix(p, "/") {
			p += "**"
		}
		p = strings.TrimPrefix(p, "/")
		q := regexp.QuoteMeta(p)
		q = strings.ReplaceAll(q, `\*\*/`, "(?:.*/)?")
		q = strings.ReplaceAll(q, `\*\*`, ".*")
		q = strings.ReplaceAll(q, `\*`, "[^/]*")
		q = strings.ReplaceAll(q, `\?`, "[^/]")
		alternatives = append(alternatives, prefix+q)
	}
	if len(alternatives) == 0 {
		return func(string) bool { return true }, nil
	}
	re, err := regexp.Compile("(?s)^(?:" + strings.Join(alternatives, "|") + ")$")
	if err != nil {
		return nil, errors.New("those file patterns aren't valid")
	}
	return re.MatchString, nil
}

func (a *App) PreviewSearch(ctx context.Context, q Search, branches []string) (*Plan, error) {
	switch {
	case q.Find == "":
		return nil, errors.New("enter the text to search for")
	case q.Remove && strings.TrimSpace(q.Find) == "":
		return nil, errors.New("removing every line that contains only a space would empty most files; search for something more specific")
	case strings.ContainsAny(q.Find+q.Replace, "\r\n"):
		return nil, errors.New("the search and replacement text must each be a single line")
	case q.Find == q.Replace && !q.Remove:
		return nil, errors.New("the search and replacement text are the same")
	}
	matches, err := fileFilter(q.Files)
	if err != nil {
		return nil, err
	}
	s, err := a.session()
	if err != nil {
		return nil, err
	}
	defer s.Close()

	type outcome struct {
		content string
		changes []LineChange
	}
	seen := map[string]outcome{} // by blob, as branches share most files
	edit := &Edit{Scope: "all", Find: q.Find, Replace: q.Replace, Remove: q.Remove}
	return a.makePlan(branches, func(name, tip string) (PlanItem, error) {
		item := PlanItem{Files: []FileChange{}, Missing: []Missing{}}
		found, err := grep(ctx, s, tip, q.Find)
		if err != nil {
			return item, err
		}
		if len(found) > 0 {
			tree, err := s.run(ctx, "ls-tree", "-r", "-z", tip)
			if err != nil {
				return item, err
			}
			for _, entry := range strings.Split(strings.TrimSuffix(tree, "\x00"), "\x00") {
				meta, path, _ := strings.Cut(entry, "\t")
				f := strings.Fields(meta)
				if len(f) != 3 || !found[path] || !matches(path) || f[1] != "blob" || f[0] == "120000" {
					continue
				}
				o, ok := seen[f[2]]
				if !ok {
					content, err := s.run(ctx, "cat-file", "blob", f[2])
					if err != nil {
						return item, err
					}
					if o.content, o.changes, _, err = applyEdits(content, []*Edit{edit}); err != nil {
						return item, err
					}
					seen[f[2]] = o
				}
				if len(o.changes) > 0 {
					item.Files = append(item.Files, FileChange{path, o.changes, f[0], o.content})
				}
			}
		}
		if len(item.Files) == 0 {
			item.Reason = "doesn't contain the text"
			if strings.TrimSpace(q.Files) != "" {
				item.Reason += " in those files"
			}
		}
		return item, nil
	})
}

// grep returns the text files of a commit that contain the string.
func grep(ctx context.Context, s *session, tip, find string) (map[string]bool, error) {
	out, err := s.run(ctx, "grep", "-I", "-l", "-z", "-F", "-e", find, tip)
	var failed *gitError
	if errors.As(err, &failed) && strings.TrimSpace(failed.stderr) == "" {
		return nil, nil // it exits with an error when nothing matches
	}
	if err != nil {
		return nil, err
	}
	files := map[string]bool{}
	for _, f := range strings.Split(strings.TrimSuffix(out, "\x00"), "\x00") {
		files[strings.TrimPrefix(f, tip+":")] = true
	}
	return files, nil
}
