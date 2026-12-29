package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	branchRefs = "refs/remotes/origin/"
	// Marks which branch tips may be squashed, and survives a restart.
	madeRefs = "refs/branchwide/made/"
)

type App struct {
	configDir, cacheDir, tmp string
	apiOverride              string // tests send API calls here instead

	settings *Settings
	remote   Remote
	repoDir  string
	def      string
	branches []Branch
	plan     *Plan
}

type Branch struct {
	Name      string `json:"name"`
	Tip       string `json:"tip"`
	Subject   string `json:"subject"`
	Age       string `json:"age"`
	CanSquash bool   `json:"canSquash"`
}

type Plan struct {
	ID    int64
	Items []PlanItem
}

type PlanItem struct {
	Branch  string       `json:"branch"`
	Files   []FileChange `json:"files"`
	Missing []Missing    `json:"missing"` // edits this branch had no place for
	Reason  string       `json:"reason,omitempty"`

	tip string
}

type FileChange struct {
	Path    string       `json:"path"`
	Changes []LineChange `json:"changes"`

	mode, content string
}

type Missing struct {
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Reason string `json:"reason"`

	satisfied bool
}

type Result struct {
	Branch string `json:"branch"`
	OK     bool   `json:"ok"`
	Commit string `json:"commit,omitempty"`
	Error  string `json:"error,omitempty"`

	RunsDeleted *int   `json:"runsDeleted,omitempty"`
	RunsError   string `json:"runsError,omitempty"`
}

func NewApp(configDir, cacheDir, tmp string) (*App, error) {
	for _, d := range []string{configDir, cacheDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	settings, err := loadSettings(filepath.Join(configDir, "settings.json"))
	if err != nil {
		return nil, err
	}
	return &App{configDir: configDir, cacheDir: cacheDir, tmp: tmp, settings: settings}, nil
}

func (a *App) session() (*session, error) {
	if a.repoDir == "" {
		return nil, errors.New("open a repository first")
	}
	return newSession(a.repoDir, a.configDir, a.tmp, a.remote, a.settings.credentialFor(a.remote))
}

// missingGit is shown on the page (starting from an icon means no terminal to read it in)
func missingGit() string {
	if _, err := exec.LookPath("git"); err != nil {
		return "Git isn't installed, or can't be found. Install it from git-scm.com, then quit and start " + appName + " again."
	}
	return ""
}

func (a *App) Open(ctx context.Context, address string) error {
	if problem := missingGit(); problem != "" {
		return errors.New(problem)
	}
	remote, err := parseRemote(address)
	if err != nil {
		return err
	}
	cred := a.settings.credentialFor(remote)
	if remote.Kind == "ssh" && cred == nil {
		return &AuthError{Kind: "ssh", Host: remote.Host, Msg: "Add an SSH key for " + remote.Host}
	}
	dir := filepath.Join(a.cacheDir, fmt.Sprintf("%x.git", sha256.Sum256([]byte(remote.URL)))[:28])
	s, err := newSession(dir, a.configDir, a.tmp, remote, cred)
	if err != nil {
		return err
	}
	defer s.Close()
	if _, err := s.run(ctx, "init", "--quiet", "--bare", "--template="); err != nil {
		return err
	}
	if _, err := s.run(ctx, "fetch", "--quiet", "--prune", "--no-tags", "--no-write-fetch-head", remote.URL,
		"+refs/heads/*:"+branchRefs+"*", "+refs/tags/*:refs/tags/*"); err != nil {
		return s.explain(err)
	}
	branches, err := listBranches(ctx, s)
	if err != nil {
		return err
	}
	if len(branches) == 0 {
		return errors.New("that repository has no branches yet")
	}
	def := ""
	if head, err := s.run(ctx, "ls-remote", "--symref", remote.URL, "HEAD"); err == nil {
		if rest, ok := strings.CutPrefix(head, "ref: refs/heads/"); ok {
			def, _, _ = strings.Cut(rest, "\t")
		}
	}
	a.remote, a.repoDir, a.def, a.branches, a.plan = remote, dir, def, branches, nil
	if a.detect(ctx, a.apiLogin()) {
		return a.settings.save()
	}
	return nil
}

func listBranches(ctx context.Context, s *session) ([]Branch, error) {
	made := map[string]bool{}
	refs, err := s.run(ctx, "for-each-ref", "--format=%(objectname)", madeRefs)
	if err != nil {
		return nil, err
	}
	for _, sha := range strings.Fields(refs) {
		made[sha] = true
	}
	out, err := s.run(ctx, "for-each-ref", "--sort=-committerdate",
		"--format=%(refname:lstrip=3)%00%(objectname)%00%(parent)%00%(committerdate:relative)%00%(subject)", branchRefs)
	if err != nil {
		return nil, err
	}
	var branches []Branch
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		f := strings.SplitN(line, "\x00", 5)
		if len(f) != 5 {
			continue
		}
		branches = append(branches, Branch{Name: f[0], Tip: f[1], Age: f[3], Subject: f[4],
			CanSquash: made[f[1]] && len(strings.Fields(f[2])) == 1})
	}
	return branches, nil
}

func (a *App) refresh(ctx context.Context, s *session) error {
	branches, err := listBranches(ctx, s)
	if err == nil {
		a.branches = branches
	}
	return err
}

func (a *App) tip(branch string) (string, error) {
	for _, b := range a.branches {
		if b.Name == branch {
			return b.Tip, nil
		}
	}
	return "", fmt.Errorf("there is no branch called %s", branch)
}

func (a *App) Files(ctx context.Context, branch string) ([]string, error) {
	s, err := a.session()
	if err != nil {
		return nil, err
	}
	defer s.Close()
	tip, err := a.tip(branch)
	if err != nil {
		return nil, err
	}
	out, err := s.run(ctx, "ls-tree", "-r", "-z", "--name-only", tip)
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 }), nil
}

// readFile returns a reason instead of content, when the path can't be edited.
func readFile(ctx context.Context, s *session, tip, path string) (mode, content, reason string, err error) {
	out, err := s.run(ctx, "ls-tree", "-z", tip, "--", path)
	if err != nil {
		return "", "", "", err
	}
	meta, name, _ := strings.Cut(strings.TrimSuffix(out, "\x00"), "\t")
	f := strings.Fields(meta)
	if len(f) != 3 || name != path {
		return "", "", "doesn't have this file", nil
	}
	if f[1] != "blob" || f[0] == "120000" {
		return "", "", "this path isn't a regular file here", nil
	}
	content, err = s.run(ctx, "cat-file", "blob", f[2])
	return f[0], content, "", err
}

func (a *App) File(ctx context.Context, branch, path string) ([]string, error) {
	s, err := a.session()
	if err != nil {
		return nil, err
	}
	defer s.Close()
	tip, err := a.tip(branch)
	if err != nil {
		return nil, err
	}
	_, content, reason, err := readFile(ctx, s, tip, path)
	if err != nil {
		return nil, err
	}
	if reason != "" {
		return nil, fmt.Errorf("%s: %s", branch, reason)
	}
	if isBinary(content) {
		return nil, errors.New("that file is binary, so it can't be edited here")
	}
	lines := splitLines(content)
	for i := range lines {
		lines[i] = lineBody(lines[i])
	}
	return lines, nil
}

// Preview works out what every branch would get. With needAll, a branch that
// lacks any of the lines is left alone
func (a *App) Preview(ctx context.Context, edits []Edit, needAll bool, branches []string) (*Plan, error) {
	if len(edits) == 0 {
		return nil, errors.New("click at least one line to change")
	}
	var paths []string
	byPath := map[string][]*Edit{}
	for i := range edits {
		e := &edits[i]
		if err := e.validate(); err != nil {
			return nil, err
		}
		if byPath[e.Path] == nil {
			paths = append(paths, e.Path)
		}
		byPath[e.Path] = append(byPath[e.Path], e)
	}
	s, err := a.session()
	if err != nil {
		return nil, err
	}
	defer s.Close()
	return a.makePlan(branches, func(name, tip string) (PlanItem, error) {
		item := PlanItem{Files: []FileChange{}, Missing: []Missing{}}
		for _, path := range paths {
			mode, content, reason, err := readFile(ctx, s, tip, path)
			if err != nil {
				return item, err
			}
			if reason != "" {
				for _, e := range byPath[path] {
					item.Missing = append(item.Missing, Missing{path, e.Line, reason, e.Remove})
				}
				continue
			}
			edited, changes, reasons, err := applyEdits(content, byPath[path])
			if err != nil {
				return item, fmt.Errorf("%s in %s: %w", name, path, err)
			}
			for i, e := range byPath[path] {
				if reasons[i] != "" {
					item.Missing = append(item.Missing, Missing{path, e.Line, reasons[i], satisfied(reasons[i])})
				}
			}
			if len(changes) > 0 {
				item.Files = append(item.Files, FileChange{path, changes, mode, edited})
			}
		}
		item.decide(needAll, len(edits))
		return item, nil
	})
}

func (a *App) makePlan(branches []string, each func(name, tip string) (PlanItem, error)) (*Plan, error) {
	if len(branches) == 0 {
		return nil, errors.New("tick at least one branch")
	}
	plan := &Plan{ID: time.Now().UnixNano() / 1000}
	byTip := map[string]PlanItem{}
	for _, name := range branches {
		tip, err := a.tip(name)
		if err != nil {
			return nil, err
		}
		item, ok := byTip[tip]
		if !ok {
			if item, err = each(name, tip); err != nil {
				return nil, err
			}
			byTip[tip] = item
		}
		item.Branch, item.tip = name, tip
		plan.Items = append(plan.Items, item)
	}
	a.plan = plan
	return plan, nil
}

// decide settles whether the branch is left alone, and says why.
func (item *PlanItem) decide(needAll bool, edits int) {
	var absent []Missing
	for _, m := range item.Missing {
		if !m.satisfied {
			absent = append(absent, m)
		}
	}
	if len(item.Files) > 0 && (len(absent) == 0 || !needAll) {
		return
	}
	item.Files = []FileChange{}
	switch {
	case len(absent) == 0:
		item.Reason = item.Missing[0].Reason
	case edits == 1:
		item.Reason = absent[0].Reason
	default:
		var parts []string
		for _, m := range absent {
			parts = append(parts, fmt.Sprintf("%s line %d: %s", m.Path, m.Line, m.Reason))
		}
		item.Reason = strings.Join(parts, "; ")
	}
}

func (a *App) identity() ([]string, error) {
	name, email := strings.TrimSpace(a.settings.Name), strings.TrimSpace(a.settings.Email)
	if name == "" || email == "" {
		return nil, errors.New("add the name and email to put on commits, under Credentials")
	}
	return []string{"GIT_COMMITTER_NAME=" + name, "GIT_COMMITTER_EMAIL=" + email}, nil
}

// update is one branch moving from the tip that was fetched to a new commit.
type update struct{ branch, from, to string }

// CommitAndPush makes the previewed change on the chosen branches.
func (a *App) CommitAndPush(ctx context.Context, planID int64, branches []string, message string) ([]Result, error) {
	if a.plan == nil || a.plan.ID != planID {
		return nil, errors.New("that preview is out of date; preview the change again")
	}
	if strings.TrimSpace(message) == "" {
		return nil, errors.New("enter a commit message")
	}
	committer, err := a.identity()
	if err != nil {
		return nil, err
	}
	env := append(committer,
		"GIT_AUTHOR_NAME="+strings.TrimSpace(a.settings.Name), "GIT_AUTHOR_EMAIL="+strings.TrimSpace(a.settings.Email))
	s, err := a.session()
	if err != nil {
		return nil, err
	}
	defer s.Close()

	wanted := map[string]bool{}
	for _, b := range branches {
		wanted[b] = true
	}
	// Branches that share a tip get the same new commit, so they stay equal
	// rather than gaining twin commits that git sees as diverged.
	made := map[string]string{}
	blobs := map[string]string{}
	var updates []update
	for _, item := range a.plan.Items {
		if !wanted[item.Branch] || len(item.Files) == 0 {
			continue
		}
		if made[item.tip] == "" {
			tree, err := writeTree(ctx, s, item, blobs)
			if err != nil {
				return nil, err
			}
			out, err := s.runWith(ctx, call{env: env, stdin: strings.TrimSpace(message) + "\n"},
				"commit-tree", tree, "-p", item.tip, "-F", "-")
			if err != nil {
				return nil, err
			}
			made[item.tip] = strings.TrimSpace(out)
		}
		updates = append(updates, update{item.Branch, item.tip, made[item.tip]})
	}
	if len(updates) == 0 {
		return nil, errors.New("none of the ticked branches have a change to make")
	}
	results, err := a.push(ctx, s, updates)
	if err != nil {
		return nil, err
	}
	a.plan = nil
	return results, a.refresh(ctx, s)
}

// writeTree builds the branch's new tree. blobs maps content already stored to
// its hash, since branches mostly end up with the same files.
func writeTree(ctx context.Context, s *session, item PlanItem, blobs map[string]string) (string, error) {
	var entries strings.Builder
	for _, f := range item.Files {
		if blobs[f.content] == "" {
			out, err := s.runWith(ctx, call{stdin: f.content}, "hash-object", "-w", "--stdin")
			if err != nil {
				return "", err
			}
			blobs[f.content] = strings.TrimSpace(out)
		}
		fmt.Fprintf(&entries, "%s %s\t%s\x00", f.mode, blobs[f.content], f.Path)
	}
	index := call{env: []string{"GIT_INDEX_FILE=" + filepath.Join(s.tmp, "index")}}
	if _, err := s.runWith(ctx, index, "read-tree", item.tip); err != nil {
		return "", err
	}
	index.stdin = entries.String()
	if _, err := s.runWith(ctx, index, "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	tree, err := s.runWith(ctx, index, "write-tree")
	return strings.TrimSpace(tree), err
}

var rejection = regexp.MustCompile(`\((.+)\)\s*$`)

// push moves remote branches, each only if it is still at the commit we
// fetched. Local refs follow only for branches the server accepted.
func (a *App) push(ctx context.Context, s *session, updates []update) ([]Result, error) {
	var results []Result
	const batch = 50 // keeps the command line within Windows' limit
	for start := 0; start < len(updates); start += batch {
		part := updates[start:min(start+batch, len(updates))]
		args := []string{"push", "--porcelain"}
		var specs []string
		for _, u := range part {
			args = append(args, "--force-with-lease=refs/heads/"+u.branch+":"+u.from)
			specs = append(specs, u.to+":refs/heads/"+u.branch)
		}
		out, pushErr := s.run(ctx, append(append(args, a.remote.URL), specs...)...)

		status := map[string]string{}
		for _, line := range strings.Split(out, "\n") {
			f := strings.SplitN(line, "\t", 3)
			if len(f) == 3 && len(f[0]) == 1 {
				if _, ref, ok := strings.Cut(f[1], ":refs/heads/"); ok {
					status[ref] = f[0] + f[2]
				}
			}
		}
		for _, u := range part {
			r := Result{Branch: u.branch, Commit: u.to}
			line, reported := status[u.branch]
			switch {
			case !reported:
				if pushErr == nil {
					pushErr = errors.New("the server didn't report a result")
				}
				err := s.explain(pushErr)
				var auth *AuthError
				if errors.As(err, &auth) && len(results) == 0 {
					return nil, err
				}
				r.Error = err.Error()
			case line[0] == '!':
				r.Error = explainRejection(line, pushErr)
			default:
				r.OK = true
				if _, err := s.run(ctx, "update-ref", branchRefs+u.branch, u.to); err != nil {
					return nil, err
				}
				if _, err := s.run(ctx, "update-ref", madeRefs+u.to, u.to); err != nil {
					return nil, err
				}
			}
			results = append(results, r)
		}
	}
	return results, nil
}

func explainRejection(line string, pushErr error) string {
	if strings.Contains(line, "stale info") {
		return "someone else has pushed to this branch since it was loaded; reload and try again"
	}
	reason := strings.TrimSpace(line[1:])
	if m := rejection.FindStringSubmatch(line); m != nil {
		reason = m[1]
	}
	msg := "the server refused it: " + reason
	// Servers put the useful part (such as which protection rule is applied)
	// in "remote:" lines rather than in the per-branch status.
	var g *gitError
	if errors.As(pushErr, &g) {
		for _, l := range strings.Split(g.stderr, "\n") {
			if text, ok := strings.CutPrefix(l, "remote:"); ok && strings.TrimSpace(text) != "" {
				msg += "\n" + strings.TrimSpace(text)
			}
		}
	}
	return msg
}

type commit struct {
	tree, author, encoding, message string
	parents                         []string
	signed                          bool
}

func (c commit) subject() string {
	first, _, _ := strings.Cut(strings.TrimSpace(c.message), "\n")
	return first
}

func readCommit(ctx context.Context, s *session, sha string) (commit, error) {
	raw, err := s.run(ctx, "cat-file", "commit", sha)
	if err != nil {
		return commit{}, err
	}
	var c commit
	header, message, _ := strings.Cut(raw, "\n\n")
	c.message = message
	for _, line := range strings.Split(header, "\n") {
		key, value, _ := strings.Cut(line, " ")
		switch key {
		case "tree":
			c.tree = value
		case "parent":
			c.parents = append(c.parents, value)
		case "author":
			c.author = value
		case "encoding":
			c.encoding = value
		case "gpgsig", "gpgsig-sha256":
			c.signed = true
		}
	}
	return c, nil
}

type SquashItem struct {
	Branch   string   `json:"branch"`
	Subject  string   `json:"subject"`
	Previous string   `json:"previous"`
	Warnings []string `json:"warnings"`
}

func (a *App) squashable(name string) (Branch, error) {
	for _, b := range a.branches {
		if b.Name == name {
			if !b.CanSquash {
				return b, fmt.Errorf("the latest commit on %s wasn't made here, so it won't be squashed", name)
			}
			return b, nil
		}
	}
	return Branch{}, fmt.Errorf("there is no branch called %s", name)
}

// SquashCheck describes what squashing would rewrite, for the confirmation.
func (a *App) SquashCheck(ctx context.Context, names []string) ([]SquashItem, error) {
	s, err := a.session()
	if err != nil {
		return nil, err
	}
	defer s.Close()
	selected := map[string]bool{}
	for _, n := range names {
		selected[n] = true
	}
	var items []SquashItem
	for _, name := range names {
		b, err := a.squashable(name)
		if err != nil {
			return nil, err
		}
		tip, err := readCommit(ctx, s, b.Tip)
		if err != nil {
			return nil, err
		}
		previous, err := readCommit(ctx, s, tip.parents[0])
		if err != nil {
			return nil, err
		}
		item := SquashItem{Branch: name, Subject: tip.subject(), Previous: previous.subject(), Warnings: []string{}}
		for _, sha := range []string{tip.parents[0], b.Tip} {
			tags, err := s.run(ctx, "for-each-ref", "--points-at="+sha, "--format=%(refname:lstrip=2)", "refs/tags")
			if err != nil {
				return nil, err
			}
			if names := strings.Fields(tags); len(names) > 0 {
				item.Warnings = append(item.Warnings, "Tag "+shortList(names)+" will keep pointing at the old commit")
			}
		}
		out, err := s.run(ctx, "for-each-ref", "--contains="+tip.parents[0], "--format=%(objectname) %(refname:lstrip=3)", branchRefs)
		if err != nil {
			return nil, err
		}
		var others []string
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			sha, other, _ := strings.Cut(line, " ")
			if other != "" && other != name && !(selected[other] && sha == b.Tip) {
				others = append(others, other)
			}
		}
		if len(others) > 0 {
			item.Warnings = append(item.Warnings, "The previous commit is also on "+shortList(others)+", so histories will diverge there")
		}
		if previous.signed {
			item.Warnings = append(item.Warnings, "The previous commit is signed and will lose its signature")
		}
		items = append(items, item)
	}
	return items, nil
}

func shortList(names []string) string {
	if len(names) > 4 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:3], ", "), len(names)-3)
	}
	return strings.Join(names, ", ")
}

// Squash folds each branch's latest commit into the one before it, which keeps
// its author, date and message, and force-pushes the result. With deleteRuns it
// then deletes the CI runs of the commit that was folded in.
func (a *App) Squash(ctx context.Context, names []string, addMessage, deleteRuns bool) ([]Result, error) {
	host, status := a.forge()
	if deleteRuns && host == nil {
		return nil, errors.New("the old runs can't be deleted. " + status.Problem)
	}
	committer, err := a.identity()
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, errors.New("choose at least one branch to squash")
	}
	s, err := a.session()
	if err != nil {
		return nil, err
	}
	defer s.Close()
	made := map[string]string{}
	inner := map[string]string{} // squashed commit (the previous commit it replaced)
	var updates []update
	for _, name := range names {
		b, err := a.squashable(name)
		if err != nil {
			return nil, err
		}
		if made[b.Tip] == "" {
			sha, previous, err := squashCommit(ctx, s, b.Tip, addMessage, committer)
			if err != nil {
				return nil, err
			}
			made[b.Tip], inner[sha] = sha, previous
		}
		updates = append(updates, update{name, b.Tip, made[b.Tip]})
	}
	results, err := a.push(ctx, s, updates)
	if err != nil {
		return nil, err
	}
	for _, r := range results {
		if !r.OK {
			continue
		}
		// push marked the result; it may only be squashed again if the
		// commit it replaced was marked. Lets not eat git history (could be bad)
		if _, err := s.run(ctx, "rev-parse", "--verify", "--quiet", madeRefs+inner[r.Commit]); err != nil {
			if _, err := s.run(ctx, "update-ref", "-d", madeRefs+r.Commit); err != nil {
				return nil, err
			}
		}
	}
	if deleteRuns {
		oldTip := map[string]string{}
		for _, u := range updates {
			oldTip[u.branch] = u.from
		}
		for i := range results {
			r := &results[i]
			if !r.OK {
				continue
			}
			n, err := host.deleteRuns(ctx, oldTip[r.Branch], r.Branch)
			r.RunsDeleted = &n
			if err != nil {
				r.RunsError = err.Error()
			}
		}
	}
	a.plan = nil
	return results, a.refresh(ctx, s)
}

var authorLine = regexp.MustCompile(`^(.*?) ?<(.*)> (\d+ [+-]\d+)$`)

func squashCommit(ctx context.Context, s *session, tipSHA string, addMessage bool, committer []string) (sha, previousSHA string, err error) {
	tip, err := readCommit(ctx, s, tipSHA)
	if err != nil {
		return "", "", err
	}
	previousSHA = tip.parents[0]
	previous, err := readCommit(ctx, s, previousSHA)
	if err != nil {
		return "", "", err
	}
	m := authorLine.FindStringSubmatch(previous.author)
	if m == nil {
		return "", "", fmt.Errorf("couldn't read the author of commit %.8s", previousSHA)
	}
	env := append([]string{"GIT_AUTHOR_NAME=" + m[1], "GIT_AUTHOR_EMAIL=" + m[2], "GIT_AUTHOR_DATE=@" + m[3]}, committer...)
	message := previous.message
	if addMessage {
		message = strings.TrimRight(message, "\n") + "\n\n" + tip.message
	}
	args := []string{"commit-tree", tip.tree}
	if previous.encoding != "" {
		args = append([]string{"-c", "i18n.commitEncoding=" + previous.encoding}, args...)
	}
	for _, p := range previous.parents {
		args = append(args, "-p", p)
	}
	out, err := s.runWith(ctx, call{env: env, stdin: message}, append(args, "-F", "-")...)
	return strings.TrimSpace(out), previousSHA, err
}
