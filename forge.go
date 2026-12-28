package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Everything git does works the same on any host. This file is for the one
// thing that needs a host's own API: deleting the CI runs of a squashed commit.

const (
	github  = "github"
	gitlab  = "gitlab"
	gitea   = "gitea"
	forgejo = "forgejo"
)

var knownHosts = map[string]string{
	"github.com":   github,
	"gitlab.com":   gitlab,
	"gitea.com":    gitea,
	"codeberg.org": forgejo,
}

// These answer SSH on port 443 for networks that block port 22.
var sshAliases = map[string]string{
	"ssh.github.com":    "github.com",
	"altssh.gitlab.com": "gitlab.com",
}

var tokenNeeds = map[string]string{
	github:  "The token needs Actions: Read and write, or the repo scope on a classic token.",
	gitlab:  "The token needs the api scope, and you need the Owner role on the project.",
	gitea:   "The token needs write access to repositories.",
	forgejo: "The token needs write access to repositories.",
}

var limits = map[string]string{
	gitlab:  "Merge request pipelines are left alone.",
	gitea:   "Needs Gitea 1.25 or newer. Cancelling a run that is still going needs Gitea 28 or newer.",
	forgejo: "Works with Forgejo 16 and 17. Older versions may not offer it.",
}

func validService(s string) bool { return s == "" || tokenNeeds[s] != "" }

var apiClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 || req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
			return errors.New("the server redirected somewhere else, so the token wasn't sent on")
		}
		return nil
	},
}

func (c *Credential) service() string {
	if c.Service != "" {
		return c.Service
	}
	return c.Detected
}

func (a *App) webAddress(host string) string {
	if a.apiOverride != "" {
		return a.apiOverride
	}
	return "https://" + host
}

// detect fills in what a login's host runs, unless that was chosen by hand.
func (a *App) detect(ctx context.Context, c *Credential) (changed bool) {
	if c == nil || c.Kind != "https" || c.service() != "" {
		return false
	}
	if c.Detected = knownHosts[c.Host]; c.Detected == "" {
		c.Detected = detectService(ctx, a.webAddress(c.Host))
	}
	return c.Detected != ""
}

// detectService asks for version numbers, without sending the login
func detectService(ctx context.Context, address string) string {
	type reply struct {
		status           int
		json, gitlab     bool
		Version, Message string
	}
	ask := func(path string) (r reply) {
		ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, "GET", address+path, nil)
		if err != nil {
			return
		}
		req.Header.Set("User-Agent", "branchwide")
		resp, err := apiClient.Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		r.json = json.Unmarshal(body, &r) == nil
		r.status, r.gitlab = resp.StatusCode, resp.Header.Get("X-Gitlab-Meta") != ""
		return
	}
	var replies [3]reply
	var wait sync.WaitGroup
	for i, path := range []string{"/api/v4/version", "/api/forgejo/v1/version", "/api/v1/version"} {
		wait.Add(1)
		go func() {
			defer wait.Done()
			replies[i] = ask(path)
		}()
	}
	wait.Wait()
	gl, fj, gt := replies[0], replies[1], replies[2]

	tells := func(r reply) bool { return r.json && r.status == 200 && r.Version != "" }
	// A proxy that refuses everything would look the same on every path.
	refuses := func(r reply) bool {
		return r.json && r.Message != "" && (r.status == 401 || r.status == 403) && r.status != gl.status
	}
	switch {
	case tells(fj), tells(gt) && strings.Contains(gt.Version, "gitea-"):
		return forgejo
	case tells(gt):
		return gitea
	case gl.gitlab, tells(gl), gl.status == 401 && strings.HasPrefix(gl.Message, "401"):
		return gitlab
	case refuses(fj):
		return forgejo
	case refuses(gt):
		return gitea
	}
	return ""
}

// apiLogin finds the HTTPS login to use for the open repository's API
// An SSH key is no use there
func (a *App) apiLogin() *Credential {
	if a.remote.Kind == "https" {
		return a.settings.credentialFor(a.remote)
	}
	if a.remote.Kind != "ssh" {
		return nil
	}
	host := a.remote.hostname()
	if real := sshAliases[host]; real != "" {
		host = real
	}
	var found *Credential
	for i := range a.settings.Credentials {
		c := &a.settings.Credentials[i]
		if c.Kind != "https" {
			continue
		}
		if c.Host == host {
			return c
		}
		if (Remote{Host: c.Host}).hostname() == host {
			found = c // the web server is on a port of its own
		}
	}
	return found
}

// ciRun is a workflow run, or on GitLab a pipeline. Each service has its own
// names for the commit and branch.
type ciRun struct {
	ID         int64  `json:"id"`
	Status     string `json:"status"`
	HeadSHA    string `json:"head_sha"`    // GitHub, Gitea
	HeadBranch string `json:"head_branch"` // GitHub, Gitea
	CommitSHA  string `json:"commit_sha"`  // Forgejo
	PrettyRef  string `json:"prettyref"`   // Forgejo
	SHA        string `json:"sha"`         // GitLab
	Ref        string `json:"ref"`         // GitLab
}

func (r ciRun) commit() string { return r.HeadSHA + r.CommitSHA + r.SHA }
func (r ciRun) branch() string { return r.HeadBranch + r.PrettyRef + r.Ref }

type forge struct {
	service, runs, token string
	poll, patience       time.Duration
}

// CIStatus tells the page whether runs can be cleaned up and, if not, why.
type CIStatus struct {
	Offer   bool   `json:"offer"`
	Ready   bool   `json:"ready"`
	Noun    string `json:"noun"`
	Problem string `json:"problem"`
	Limits  string `json:"limits"`
}

func (a *App) forge() (*forge, CIStatus) {
	status := CIStatus{Offer: a.remote.Kind == "https" || a.remote.Kind == "ssh", Noun: "workflow run"}
	if !status.Offer {
		return nil, status
	}
	login := a.apiLogin()
	if login == nil {
		host := a.remote.hostname()
		if real := sshAliases[host]; real != "" {
			host = real
		}
		status.Problem = "To use this, add an HTTPS login for " + host + " under Credentials. " + tokenNeeds[knownHosts[host]]
		return nil, status
	}
	service := login.service()
	if service == "" {
		status.Problem = appName + " couldn't tell what " + login.Host + " runs. Choose it next to that login, under Credentials."
		return nil, status
	}
	if service == gitlab {
		status.Noun = "pipeline"
	}
	runs := a.runsAddress(service, login.Host)
	if runs == "" {
		status.Problem = "This address doesn't look like a repository on " + login.Host + "."
		return nil, status
	}
	status.Ready, status.Limits = true, limits[service]
	return &forge{service: service, runs: runs, token: login.Token, poll: 2 * time.Second, patience: time.Minute}, status
}

func (a *App) runsAddress(service, host string) string {
	path := ""
	if strings.Contains(a.remote.URL, "://") {
		u, err := url.Parse(a.remote.URL)
		if err != nil {
			return ""
		}
		path = u.Path
	} else {
		_, path, _ = strings.Cut(a.remote.URL, ":")
	}
	parts := strings.Split(strings.TrimSuffix(strings.Trim(path, "/"), ".git"), "/")
	if len(parts) < 2 || slices.Contains(parts, "") {
		return ""
	}
	web := a.webAddress(host)
	if service == gitlab {
		// Projects can sit in nested groups; the whole path is one identifier.
		return web + "/api/v4/projects/" + url.PathEscape(strings.Join(parts, "/")) + "/pipelines"
	}
	n := len(parts) - 2
	repo := "/repos/" + url.PathEscape(parts[n]) + "/" + url.PathEscape(parts[n+1]) + "/actions/runs"
	if service == github {
		if host == "github.com" && a.apiOverride == "" {
			return "https://api.github.com" + repo
		}
		return web + "/api/v3" + repo // GitHub Enterprise Server
	}
	if n > 0 && a.remote.Kind == "https" {
		web += "/" + strings.Join(parts[:n], "/") // hosted under a sub-path
	}
	return web + "/api/v1" + repo
}

func (f *forge) do(ctx context.Context, method, path string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, f.runs+path, nil)
	if err != nil {
		return 0, err
	}
	scheme := "Bearer "
	if f.service == gitea || f.service == forgejo {
		scheme = "token "
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", scheme+f.token)
	req.Header.Set("User-Agent", "branchwide")
	resp, err := apiClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("couldn't reach the server: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 300 {
		var problem struct{ Message any }
		_ = json.Unmarshal(body, &problem)
		msg := fmt.Sprintf("the server answered %d", resp.StatusCode)
		if text, ok := problem.Message.(string); ok && text != "" {
			msg += " (" + text + ")"
		}
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			msg += ". " + tokenNeeds[f.service]
		}
		return resp.StatusCode, errors.New(msg)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return resp.StatusCode, errors.New("the server's answer wasn't what " + f.service + " sends; check what the host runs, under Credentials")
		}
	}
	return resp.StatusCode, nil
}

func (f *forge) finished(r ciRun) bool {
	switch f.service {
	case forgejo:
		return slices.Contains([]string{"success", "failure", "cancelled", "skipped"}, r.Status)
	case gitlab:
		// "manual" is waiting for somebody to press a button
		return slices.Contains([]string{"success", "failed", "canceled", "skipped", "manual"}, r.Status)
	}
	return r.Status == "completed"
}

func (f *forge) runsFor(ctx context.Context, sha, branch string) ([]ciRun, error) {
	var queries []url.Values
	switch f.service {
	case gitlab:
		// Child pipelines are neither listed nor deleted along with their parent.
		queries = []url.Values{
			{"sha": {sha}, "ref": {branch}, "source": {"parent_pipeline"}, "per_page": {"50"}},
			{"sha": {sha}, "ref": {branch}, "per_page": {"50"}},
		}
	case forgejo:
		queries = []url.Values{{"head_sha": {sha}, "ref": {"refs/heads/" + branch}, "limit": {"50"}}}
	case gitea:
		queries = []url.Values{{"head_sha": {sha}, "branch": {branch}, "limit": {"50"}}}
	default:
		queries = []url.Values{{"head_sha": {sha}, "branch": {branch}, "per_page": {"50"}}}
	}
	var found []ciRun
	seen := map[int64]bool{}
	for _, query := range queries {
		// Servers may cap the page size below what was asked for, so a short
		// page doesn't mean the last one; a page with nothing new does.
		for page, more := 1, true; more && page <= 200; page++ {
			query.Set("page", fmt.Sprint(page))
			var list struct {
				Runs []ciRun `json:"workflow_runs"`
			}
			var out any = &list
			if f.service == gitlab {
				out = &list.Runs
			}
			if _, err := f.do(ctx, "GET", "?"+query.Encode(), out); err != nil {
				return nil, err
			}
			more = false
			for _, r := range list.Runs {
				if seen[r.ID] {
					continue
				}
				seen[r.ID], more = true, true
				// Deleting can't be undone, so the server's filtering isn't
				// taken on trust; older versions ignore filters they don't
				// know. The branch matters as well as the commit: an
				// unsquashed branch or a tag can still be using that commit.
				if r.commit() == sha && r.branch() == branch {
					found = append(found, r)
				}
			}
		}
	}
	return found, nil
}

// deleteRuns removes every run of a commit on a branch. Only finished runs can
// be deleted, so unfinished ones are cancelled and waited for.
func (f *forge) deleteRuns(ctx context.Context, sha, branch string) (deleted int, err error) {
	runs, err := f.runsFor(ctx, sha, branch)
	if err != nil {
		return 0, err
	}
	canCancel := true
	for _, r := range runs {
		if f.finished(r) {
			continue
		}
		code, err := f.do(ctx, "POST", fmt.Sprintf("/%d/cancel", r.ID), nil)
		switch {
		case err == nil, code == http.StatusConflict: // GitHub: it finished in the meantime
		case unsupported(code):
			canCancel = false // Gitea before 28, for one; it may finish by itself
		default:
			return 0, err
		}
	}
	deadline := time.Now().Add(f.patience)
	for {
		var waiting []ciRun
		for _, r := range runs {
			if !f.finished(r) {
				if _, err := f.do(ctx, "GET", fmt.Sprintf("/%d", r.ID), &r); err != nil {
					return deleted, err
				}
			}
			if !f.finished(r) {
				waiting = append(waiting, r)
				continue
			}
			code, err := f.do(ctx, "DELETE", fmt.Sprintf("/%d", r.ID), nil)
			if unsupported(code) {
				// Either the run is already gone, or this version has no way to
				// delete one. Looking it up tells which.
				if code, _ := f.do(ctx, "GET", fmt.Sprintf("/%d", r.ID), nil); code != http.StatusNotFound {
					return deleted, errors.New("this server doesn't offer deleting runs to other programs, probably because its version is too old; delete them on its website")
				}
			} else if err != nil {
				return deleted, err
			}
			deleted++
		}
		if len(waiting) == 0 {
			return deleted, nil
		}
		if time.Now().After(deadline) {
			if !canCancel {
				return deleted, fmt.Errorf("%d still running, and this server's version can't cancel them from here; delete them on its website once they finish", len(waiting))
			}
			return deleted, fmt.Errorf("%d still stopping after being cancelled; delete them on the website once they finish", len(waiting))
		}
		runs = waiting
		time.Sleep(f.poll)
	}
}

func unsupported(code int) bool {
	return code == http.StatusNotFound || code == http.StatusMethodNotAllowed
}
