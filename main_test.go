package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	// The app hands git its own executable as the login helper, which during
	// tests is this test binary.
	if os.Getenv(askpassEnv) != "" {
		os.Exit(askpass())
	}
	os.Exit(m.Run())
}

var ctx = context.Background()

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=Original", "-c", "user.email=orig@example.com"}, args...)...)
	cmd.Dir = dir
	// Settings such as commit signing would otherwise come from the computer.
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

const line = "    versionName \"3.0.1\""

// fixture has main and twin on one commit, moved with the line elsewhere and
// CRLF endings, other without the line, and nofile without the file.
func fixture(t *testing.T) (root, bare, work string) {
	root = t.TempDir()
	bare, work = filepath.Join(root, "remote.git"), filepath.Join(root, "work")
	git(t, root, "init", "-q", "--bare", "-b", "main", bare)
	git(t, root, "init", "-q", "-b", "main", work)
	f := filepath.Join(work, "app.gradle")
	write(t, f, "android {\n"+line+"\n    versionCode 40\n}\n")
	git(t, work, "add", ".")
	git(t, work, "commit", "-qm", "First")
	write(t, filepath.Join(work, "README"), "hi\n")
	git(t, work, "add", ".")
	git(t, work, "commit", "-qm", "Add readme\n\nWith a body.")
	git(t, work, "branch", "twin")
	git(t, work, "checkout", "-qb", "moved")
	write(t, f, "// new\r\n\r\nandroid {\r\n  "+line+"\r\n}")
	git(t, work, "commit", "-qam", "Move it")
	git(t, work, "checkout", "-qb", "other", "main")
	write(t, f, "android {\n    versionName \"2.0\"\n}\n")
	git(t, work, "commit", "-qam", "Old version")
	git(t, work, "checkout", "-qb", "nofile", "main")
	git(t, work, "rm", "-q", "app.gradle")
	git(t, work, "commit", "-qam", "Drop it")
	git(t, work, "push", "-q", bare, "--all")
	return
}

func newApp(t *testing.T, root string) *App {
	t.Helper()
	tmp := filepath.Join(root, "tmp dir")
	os.MkdirAll(tmp, 0o700)
	a, err := NewApp(filepath.Join(root, "config dir"), filepath.Join(root, "cache"), tmp)
	if err != nil {
		t.Fatal(err)
	}
	a.settings.Name, a.settings.Email = "Batch", "batch@example.com"
	return a
}

var all = []string{"main", "twin", "moved", "other", "nofile"}

func bump() Edit {
	return Edit{Path: "app.gradle", Scope: "same", Line: 2, LineText: line, Find: "3.0.1", Replace: "3.0.2"}
}

func commitAll(t *testing.T, a *App, e Edit, branches []string) []Result {
	t.Helper()
	plan, err := a.Preview(ctx, []Edit{e}, true, branches)
	if err != nil {
		t.Fatal(err)
	}
	results, err := a.CommitAndPush(ctx, plan.ID, branches, "Bump version")
	if err != nil {
		t.Fatal(err)
	}
	return results
}

func TestCommitThenSquash(t *testing.T) {
	root, bare, work := fixture(t)
	a := newApp(t, root)
	if err := a.Open(ctx, bare); err != nil {
		t.Fatal(err)
	}
	if a.def != "main" || len(a.branches) != 5 {
		t.Fatalf("default %q, %d branches", a.def, len(a.branches))
	}
	plan, err := a.Preview(ctx, []Edit{bump()}, true, all)
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{}
	for _, it := range plan.Items {
		reasons[it.Branch] = it.Reason
	}
	if reasons["main"] != "" || reasons["moved"] != "" || reasons["other"] != "doesn't have this line" || reasons["nofile"] != "doesn't have this file" {
		t.Fatalf("%v", reasons)
	}
	before := git(t, bare, "rev-parse", "main")
	results, err := a.CommitAndPush(ctx, plan.ID, all, "Bump version")
	if err != nil || len(results) != 3 {
		t.Fatalf("%v %v", results, err)
	}
	if git(t, bare, "rev-parse", "main~1") != before {
		t.Fatal("the change should be a commit of its own on top")
	}
	if git(t, bare, "rev-parse", "main") != git(t, bare, "rev-parse", "twin") {
		t.Fatal("branches that were equal should stay equal")
	}
	if got := git(t, bare, "log", "-1", "--format=%an <%ae> %s", "main"); got != "Batch <batch@example.com> Bump version" {
		t.Fatal(got)
	}
	raw, _ := exec.Command("git", "-C", bare, "show", "moved:app.gradle").Output()
	if want := "// new\r\n\r\nandroid {\r\n  " + strings.Replace(line, "3.0.1", "3.0.2", 1) + "\r\n}"; string(raw) != want {
		t.Fatalf("%q", raw)
	}
	if git(t, bare, "diff", "--name-only", "main~1", "main") != "app.gradle" {
		t.Fatal("other files changed")
	}

	tree := git(t, bare, "rev-parse", "main^{tree}")
	oldAuthor := git(t, bare, "log", "-1", "--format=%an %ae %ad %B", "main~1")
	git(t, bare, "tag", "v1", "main~1")
	if err := a.Open(ctx, bare); err != nil { // squashing must survive a reload
		t.Fatal(err)
	}
	items, err := a.SquashCheck(ctx, []string{"main", "twin"})
	if err != nil {
		t.Fatal(err)
	}
	if w := strings.Join(items[0].Warnings, "|"); !strings.Contains(w, "Tag v1") || !strings.Contains(w, "moved") || strings.Contains(w, "twin") {
		t.Fatal(w)
	}
	results, err = a.Squash(ctx, []string{"main", "twin"}, false, false)
	if err != nil || !results[0].OK || !results[1].OK {
		t.Fatalf("%+v %v", results, err)
	}
	if git(t, bare, "rev-parse", "main^{tree}") != tree || git(t, bare, "rev-list", "--count", "main") != "2" {
		t.Fatal("squash should keep the content and drop one commit")
	}
	if git(t, bare, "rev-parse", "main") != git(t, bare, "rev-parse", "twin") {
		t.Fatal("twins diverged")
	}
	if got := git(t, bare, "log", "-1", "--format=%an %ae %ad %B", "main"); got != oldAuthor {
		t.Fatalf("%q != %q", got, oldAuthor)
	}
	if _, err := a.Squash(ctx, []string{"main"}, false, false); err == nil {
		t.Fatal("a second squash would rewrite somebody else's commit")
	}
	if _, err := a.Squash(ctx, []string{"other"}, false, false); err == nil {
		t.Fatal("other was never changed here")
	}
	_ = work
}

func TestSquashTwoOfOurs(t *testing.T) {
	root, bare, _ := fixture(t)
	a := newApp(t, root)
	if err := a.Open(ctx, bare); err != nil {
		t.Fatal(err)
	}
	commitAll(t, a, bump(), []string{"main"})
	commitAll(t, a, Edit{Path: "app.gradle", Scope: "line", Line: 3, Find: "40", Replace: "41"}, []string{"main"})
	for range 2 {
		if r, err := a.Squash(ctx, []string{"main"}, true, false); err != nil || !r[0].OK {
			t.Fatalf("%+v %v", r, err)
		}
	}
	if n := git(t, bare, "rev-list", "--count", "main"); n != "2" {
		t.Fatal(n)
	}
	if m := git(t, bare, "log", "-1", "--format=%B", "main"); m != "Add readme\n\nWith a body.\n\nBump version\n\nBump version" {
		t.Fatalf("%q", m)
	}
	if _, err := a.Squash(ctx, []string{"main"}, false, false); err == nil {
		t.Fatal("nothing of ours is left to squash")
	}
}

func TestSomeoneElsePushedFirst(t *testing.T) {
	root, bare, work := fixture(t)
	a := newApp(t, root)
	if err := a.Open(ctx, bare); err != nil {
		t.Fatal(err)
	}
	git(t, work, "checkout", "-q", "main")
	git(t, work, "commit", "-q", "--allow-empty", "-m", "Theirs")
	git(t, work, "push", "-q", bare, "main")
	theirs := git(t, bare, "rev-parse", "main")
	r := commitAll(t, a, bump(), []string{"main", "moved"})
	if r[0].OK || !strings.Contains(r[0].Error, "someone else") || !r[1].OK {
		t.Fatalf("%+v", r)
	}

	if err := a.Open(ctx, bare); err != nil {
		t.Fatal(err)
	}
	commitAll(t, a, bump(), []string{"main"})
	git(t, work, "pull", "-q", "--ff-only", bare, "main")
	git(t, work, "commit", "-q", "--allow-empty", "-m", "Theirs again")
	git(t, work, "push", "-q", bare, "main")
	theirs2 := git(t, bare, "rev-parse", "main")
	r, err := a.Squash(ctx, []string{"main"}, false, false)
	if err != nil || r[0].OK {
		t.Fatalf("%+v %v", r, err)
	}
	if git(t, bare, "rev-parse", "main") != theirs2 {
		t.Fatal("their commit was overwritten")
	}
	git(t, bare, "merge-base", "--is-ancestor", theirs, "main")
}

func TestServerRefusal(t *testing.T) {
	root, bare, _ := fixture(t)
	hook := filepath.Join(bare, "hooks", "update")
	os.MkdirAll(filepath.Dir(hook), 0o755)
	os.WriteFile(hook, []byte("#!/bin/sh\n[ \"$1\" != refs/heads/main ] || { echo 'main is protected'; exit 1; }\n"), 0o755)
	a := newApp(t, root)
	if err := a.Open(ctx, bare); err != nil {
		t.Fatal(err)
	}
	r := commitAll(t, a, bump(), []string{"main", "twin"})
	if r[0].OK || !strings.Contains(r[0].Error, "main is protected") || !r[1].OK {
		t.Fatalf("%+v", r)
	}
}

func TestApply(t *testing.T) {
	src := "a 1\nb 1 1\n\na 1\n"
	for _, c := range []struct {
		e            Edit
		want, reason string
	}{
		{Edit{Scope: "all", Find: "1", Replace: "2"}, "a 2\nb 2 2\n\na 2\n", ""},
		{Edit{Scope: "line", Line: 2, Find: "1", Replace: ""}, "a 1\nb  \n\na 1\n", ""},
		{Edit{Scope: "same", LineText: " a 1", Find: "1", Replace: "2"}, "a 2\nb 1 1\n\na 2\n", ""},
		{Edit{Scope: "line", Line: 9, Find: "1", Replace: "2"}, "", "the file has only 4 lines"},
		{Edit{Scope: "line", Line: 1, Find: "9", Replace: "1"}, "", "already has the new text"},
		{Edit{Scope: "same", LineText: "a 9", Find: "9", Replace: "1"}, "", "already has the new text"},
	} {
		got, changes, reasons, err := applyEdits(src, []*Edit{&c.e})
		reason := reasons[0]
		if len(changes) == 0 {
			got = ""
		}
		if err != nil || got != c.want || reason != c.reason {
			t.Errorf("%+v: %q %q", c.e, got, reason)
		}
	}
	if _, _, r, _ := applyEdits("", []*Edit{{Scope: "all", Find: "x", Replace: "y"}}); r[0] == "" {
		t.Error("an empty file can't change")
	}
}

func TestParseRemote(t *testing.T) {
	for in, want := range map[string]Remote{
		"https://me@Codeberg.org/a/b.git": {"https", "https://Codeberg.org/a/b.git", "codeberg.org"},
		"git@codeberg.org:a/b.git":        {"ssh", "git@codeberg.org:a/b.git", "codeberg.org"},
		"ssh://git@h:2222/a":              {"ssh", "ssh://git@h:2222/a", "h:2222"},
	} {
		if got, err := parseRemote(in); err != nil || got != want {
			t.Errorf("%s: %+v %v", in, got, err)
		}
	}
	for _, in := range []string{"", "--upload-pack=x", "ext::sh -c id", "https://u:p@h/x", "codeberg.org:a/b", "nowhere", "ssh://-oProxyCommand=x/y"} {
		if got, err := parseRemote(in); err == nil {
			t.Errorf("%q was accepted as %+v", in, got)
		}
	}
}

func TestHTTPSLogin(t *testing.T) {
	root, bare, _ := fixture(t)
	git(t, bare, "config", "http.receivepack", "true")
	execPath := git(t, root, "--exec-path")
	backend := &cgi.Handler{Path: filepath.Join(execPath, "git-http-backend"),
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=me"}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "me" || p != "s3cret token" {
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	defer srv.Close()
	ca := filepath.Join(root, "ca.pem")
	write(t, ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	t.Setenv("GIT_SSL_CAINFO", ca)
	t.Setenv("NO_PROXY", "127.0.0.1")
	t.Setenv("no_proxy", "127.0.0.1")

	// A valid login stored on the computer, which must not be picked up.
	home := t.TempDir()
	t.Setenv("HOME", home)
	host := strings.TrimPrefix(srv.URL, "https://")
	write(t, filepath.Join(home, ".gitconfig"), "[credential]\n\thelper = store\n[user]\n\tname = Computer\n")
	write(t, filepath.Join(home, ".git-credentials"), "https://me:s3cret%20token@"+host+"\n")
	write(t, filepath.Join(home, ".netrc"), "machine 127.0.0.1 login me password \"s3cret token\"\n")

	a := newApp(t, root)
	address := srv.URL + "/remote.git"
	var auth *AuthError
	if err := a.Open(ctx, address); !errors.As(err, &auth) || auth.Host != host {
		t.Fatalf("want a request for credentials, got %v", err)
	}
	a.settings.setCredential(Credential{Kind: "https", Host: host, Username: "me", Token: "wrong"})
	if err := a.Open(ctx, address); !errors.As(err, &auth) || !strings.Contains(err.Error(), "didn't accept") {
		t.Fatal(err)
	}
	if err := a.settings.setCredential(Credential{Kind: "https", Host: host, Username: "me", Token: "s3cret token"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Open(ctx, address); err != nil {
		t.Fatal(err)
	}
	if r := commitAll(t, a, bump(), []string{"main"}); !r[0].OK {
		t.Fatalf("%+v", r)
	}
	if left, _ := os.ReadDir(a.tmp); len(left) != 0 {
		t.Fatal("temporary files were left behind")
	}
}

func TestSSHLogin(t *testing.T) {
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		t.Skip("sshd isn't installed")
	}
	root, bare, _ := fixture(t)
	me, _ := user.Current()
	keygen := func(name, pass string) string {
		p := filepath.Join(root, name)
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", pass, "-f", p).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		b, _ := os.ReadFile(p)
		return string(b)
	}
	keygen("host", "")
	key := keygen("client", "open sesame")
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	conf := filepath.Join(root, "sshd_config")
	write(t, conf, fmt.Sprintf("Port %d\nListenAddress 127.0.0.1\nHostKey %s/host\nAuthorizedKeysFile %s/client.pub\nPidFile none\nStrictModes no\nPermitRootLogin yes\nUsePAM no\n", port, root, root))
	os.MkdirAll("/run/sshd", 0o755)
	cmd := exec.Command(sshd, "-D", "-e", "-f", conf)
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	for range 50 {
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			c.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	a := newApp(t, root)
	address := fmt.Sprintf("ssh://%s@127.0.0.1:%d%s", me.Username, port, bare)
	var auth *AuthError
	if err := a.Open(ctx, address); !errors.As(err, &auth) || auth.Kind != "ssh" {
		t.Fatal(err)
	}
	a.settings.setCredential(Credential{Kind: "ssh", Host: "127.0.0.1", Key: key, Passphrase: "wrong"})
	if err := a.Open(ctx, address); !errors.As(err, &auth) {
		t.Fatal(err)
	}
	a.settings.setCredential(Credential{Kind: "ssh", Host: "127.0.0.1", Key: strings.ReplaceAll(key, "\n", "\r\n"), Passphrase: "open sesame"})
	if err := a.Open(ctx, address); err != nil {
		t.Fatal(err)
	}
	if r := commitAll(t, a, bump(), []string{"main"}); !r[0].OK {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(filepath.Join(a.configDir, "known_hosts")); err != nil {
		t.Fatal("the host key should be remembered in the app's own folder")
	}
}

func TestSecretsSavedOnlyWhenAsked(t *testing.T) {
	a := newApp(t, t.TempDir())
	a.settings.setCredential(Credential{Kind: "https", Host: "h", Username: "u", Token: "TOPSECRET"})
	for _, remember := range []bool{false, true, false} {
		a.settings.Remember = remember
		if err := a.settings.save(); err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(a.settings.path)
		if strings.Contains(string(data), "TOPSECRET") != remember {
			t.Fatalf("remember=%v: %s", remember, data)
		}
	}
	srv := NewServer(a, "127.0.0.1:1", func() {})
	for _, c := range []struct {
		host, token string
		code        int
	}{{"evil.example", srv.token, 403}, {"127.0.0.1:1", "", 403}, {"127.0.0.1:1", srv.token, 200}} {
		req := httptest.NewRequest("POST", "http://"+c.host+"/api/state", strings.NewReader("{}"))
		req.Header.Set("X-Branchwide-Token", c.token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != c.code || strings.Contains(rec.Body.String(), "TOPSECRET") {
			t.Errorf("%+v: %d %s", c, rec.Code, rec.Body)
		}
	}
}

func TestRunsAddress(t *testing.T) {
	for _, c := range []struct{ remote, service, host, want string }{
		{"https://github.com/me/app.git", github, "github.com", "https://api.github.com/repos/me/app/actions/runs"},
		{"ssh://git@ssh.github.com:443/me/app", github, "github.com", "https://api.github.com/repos/me/app/actions/runs"},
		{"https://ghe.example/me/app", github, "ghe.example", "https://ghe.example/api/v3/repos/me/app/actions/runs"},
		{"git@gitlab.com:group/sub/app.git", gitlab, "gitlab.com", "https://gitlab.com/api/v4/projects/group%2Fsub%2Fapp/pipelines"},
		{"git@codeberg.org:me/app.git", forgejo, "codeberg.org", "https://codeberg.org/api/v1/repos/me/app/actions/runs"},
		{"https://h.example:3000/git/me/app/", gitea, "h.example:3000", "https://h.example:3000/git/api/v1/repos/me/app/actions/runs"},
		{"https://github.com/me", github, "github.com", ""},
	} {
		r, err := parseRemote(c.remote)
		if err != nil {
			t.Fatal(err)
		}
		if got := (&App{remote: r}).runsAddress(c.service, c.host); got != c.want {
			t.Errorf("%s: %q", c.remote, got)
		}
	}
}

func TestAPILogin(t *testing.T) {
	a := &App{settings: &Settings{Credentials: []Credential{
		{Kind: "https", Host: "github.com"}, {Kind: "https", Host: "home.example:8443"}, {Kind: "ssh", Host: "only.example"},
	}}}
	for remote, want := range map[string]string{
		"git@github.com:a/b":               "github.com",
		"ssh://git@ssh.github.com:443/a/b": "github.com",
		"ssh://git@home.example:2222/a/b":  "home.example:8443",
		"https://home.example/a/b":         "", // another port may be another server
		"git@only.example:a/b":             "",
	} {
		a.remote, _ = parseRemote(remote)
		got := ""
		if c := a.apiLogin(); c != nil {
			got = c.Host
		}
		if got != want {
			t.Errorf("%s: %q", remote, got)
		}
	}
}

func TestDetectService(t *testing.T) {
	type page struct {
		code int
		body string
	}
	for name, c := range map[string]struct {
		pages    map[string]page
		fallback page
		want     string
	}{
		"forgejo":         {map[string]page{"/api/forgejo/v1/version": {200, `{"version":"17.0.4+gitea-1.22.0"}`}, "/api/v1/version": {200, `{"version":"17.0.4+gitea-1.22.0"}`}}, page{404, "no"}, forgejo},
		"private forgejo": {map[string]page{"/api/forgejo/v1/version": {403, `{"message":"sign in"}`}, "/api/v1/version": {403, `{"message":"sign in"}`}}, page{404, "no"}, forgejo},
		"gitea":           {map[string]page{"/api/v1/version": {200, `{"version":"28.5.0"}`}}, page{404, "no"}, gitea},
		"private gitea":   {map[string]page{"/api/v1/version": {403, `{"message":"sign in"}`}}, page{404, "no"}, gitea},
		"gitlab":          {map[string]page{"/api/v4/version": {401, `{"message":"401 Unauthorized"}`}}, page{404, `{"error":"404 Not Found"}`}, gitlab},
		"something else":  {nil, page{200, "<html>"}, ""},
		"refuses it all":  {nil, page{403, `{"message":"go away"}`}, ""},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				t.Error("the login was sent while detecting")
			}
			p, ok := c.pages[r.URL.Path]
			if !ok {
				p = c.fallback
			}
			w.WriteHeader(p.code)
			fmt.Fprint(w, p.body)
		}))
		if got := detectService(ctx, srv.URL); got != c.want {
			t.Errorf("%s: %q", name, got)
		}
		srv.Close()
	}
}

// fakeForge keeps runs in memory and speaks one service's dialect. It ignores
// the filters it is sent, so the app's own check is what decides.
type fakeForge struct {
	service            string
	runs               map[int64]*ciRun
	forbid             bool
	noDelete, noCancel bool
}

func (f *fakeForge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	auth := map[string]string{github: "Bearer tok", gitlab: "Bearer tok", gitea: "token tok", forgejo: "token tok"}[f.service]
	root := map[string]string{github: "/api/v3/repos/me/app/actions/runs", gitlab: "/api/v4/projects/me%2Fapp/pipelines"}[f.service]
	if root == "" {
		root = "/api/v1/repos/me/app/actions/runs"
	}
	if f.forbid || r.Header.Get("Authorization") != auth {
		w.WriteHeader(403)
		fmt.Fprint(w, `{"message":"Resource not accessible"}`)
		return
	}
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), root)
	if !ok {
		w.WriteHeader(404)
		return
	}
	if rest == "" {
		list := []*ciRun{}
		if r.FormValue("page") == "1" {
			for _, run := range f.runs {
				list = append(list, run)
			}
		}
		if f.service == gitlab {
			json.NewEncoder(w).Encode(list)
		} else {
			json.NewEncoder(w).Encode(map[string]any{"workflow_runs": list})
		}
		return
	}
	idText, action, _ := strings.Cut(rest[1:], "/")
	id, _ := strconv.ParseInt(idText, 10, 64)
	run := f.runs[id]
	switch {
	case run == nil:
		w.WriteHeader(404)
	case r.Method == "POST" && action == "cancel" && !f.noCancel:
		run.Status = "canceling"
		w.WriteHeader(202)
	case r.Method == "GET":
		json.NewEncoder(w).Encode(run)
		run.Status = f.done()
	case r.Method == "DELETE" && f.noDelete, r.Method == "POST":
		w.WriteHeader(404)
	case r.Method == "DELETE" && run.Status == f.done():
		delete(f.runs, id)
		w.WriteHeader(204)
	default:
		w.WriteHeader(400)
	}
}

func (f *fakeForge) done() string {
	return map[string]string{github: "completed", gitea: "completed", gitlab: "canceled", forgejo: "cancelled"}[f.service]
}

func (f *fakeForge) add(id int64, sha, branch, status string) {
	r := &ciRun{ID: id, Status: status}
	switch f.service {
	case gitlab:
		r.SHA, r.Ref = sha, branch
	case forgejo:
		r.CommitSHA, r.PrettyRef = sha, branch
	default:
		r.HeadSHA, r.HeadBranch = sha, branch
	}
	f.runs[id] = r
}

func TestSquashDeletesRuns(t *testing.T) {
	for _, service := range []string{github, gitlab, gitea, forgejo} {
		t.Run(service, func(t *testing.T) {
			root, bare, _ := fixture(t)
			a := newApp(t, root)
			if err := a.Open(ctx, bare); err != nil {
				t.Fatal(err)
			}
			pushed := commitAll(t, a, bump(), []string{"main", "twin", "moved"})
			old, previous := pushed[0].Commit, git(t, bare, "rev-parse", "main~1")

			host := &fakeForge{service: service, runs: map[int64]*ciRun{}}
			host.add(1, old, "main", host.done())
			host.add(2, old, "main", "running")
			host.add(3, old, "twin", host.done())
			host.add(4, old, "v1", host.done())
			host.add(5, previous, "main", host.done())
			srv := httptest.NewServer(host)
			defer srv.Close()

			if _, err := a.Squash(ctx, []string{"main"}, false, true); err == nil {
				t.Fatal("a plain folder has no runs to delete, so it should refuse before squashing")
			}
			// Pushes still go to the local repository, through git's own
			// rewriting; only the address the app works from is swapped.
			a.apiOverride = srv.URL
			git(t, a.repoDir, "config", "url."+bare+".insteadOf", "https://git.example/me/app")
			a.remote = Remote{Kind: "https", URL: "https://git.example/me/app", Host: "git.example"}
			a.settings.setCredential(Credential{Kind: "https", Host: "git.example", Username: "me", Token: "tok"})
			if _, err := a.Squash(ctx, []string{"main"}, false, true); err == nil || !strings.Contains(err.Error(), "couldn't tell") {
				t.Fatal(err)
			}
			a.settings.Credentials[0].Service = service

			r, err := a.Squash(ctx, []string{"main"}, false, true)
			if err != nil || !r[0].OK || r[0].RunsError != "" || *r[0].RunsDeleted != 2 {
				t.Fatalf("%+v %v", r, err)
			}
			if len(host.runs) != 3 || host.runs[3] == nil || host.runs[4] == nil || host.runs[5] == nil {
				t.Fatalf("wrong runs deleted, left: %v", host.runs)
			}
			host.noDelete, host.noCancel = true, true
			r, err = a.Squash(ctx, []string{"twin"}, false, true)
			if err != nil || !r[0].OK || *r[0].RunsDeleted != 0 || !strings.Contains(r[0].RunsError, "too old") {
				t.Fatalf("an old server shouldn't look like success: %+v %v", r, err)
			}
			host.forbid = true
			r, err = a.Squash(ctx, []string{"moved"}, false, true)
			if err != nil || !r[0].OK || !strings.Contains(r[0].RunsError, tokenNeeds[service]) {
				t.Fatalf("a failed clean-up shouldn't hide that the squash worked: %+v %v", r, err)
			}
		})
	}
}

func TestSeveralEditsAtOnce(t *testing.T) {
	same := func(text, find, replace string) *Edit {
		return &Edit{Scope: "same", LineText: text, Find: find, Replace: replace}
	}
	for name, c := range map[string]struct {
		src     string
		edits   []*Edit
		want    string
		reasons []string
	}{
		"swap on one line":  {"x 1 2\n", []*Edit{same("x 1 2", "1", "2"), same("x 1 2", "2", "1")}, "x 2 1\n", []string{"", ""}},
		"already swapped":   {"x 2 1\n", []*Edit{same("x 1 2", "1", "2"), same("x 1 2", "2", "1")}, "x 2 1\n", []string{alreadyDone, alreadyDone}},
		"edits don't chain": {"a 1\na 2\n", []*Edit{same("a 1", "1", "2"), same("a 2", "2", "3")}, "a 2\na 3\n", []string{"", ""}},
		"identical lines":   {"a 1\na 1\n", []*Edit{same("a 1", "1", "2"), same("a 1", "1", "2")}, "a 2\na 2\n", []string{"", ""}},
		"one missing":       {"a 1\n", []*Edit{same("a 1", "1", "2"), same("b", "b", "c")}, "a 2\n", []string{"", "doesn't have this line"}},
	} {
		got, _, reasons, err := applyEdits(c.src, c.edits)
		if err != nil || got != c.want || strings.Join(reasons, "|") != strings.Join(c.reasons, "|") {
			t.Errorf("%s: %q %q %v", name, got, reasons, err)
		}
	}
	if _, _, _, err := applyEdits("abc\n", []*Edit{same("abc", "ab", "x"), same("abc", "bc", "y")}); err == nil {
		t.Error("overlapping changes should be refused")
	}
}

func TestSeveralLinesAndFiles(t *testing.T) {
	root, bare, _ := fixture(t)
	a := newApp(t, root)
	if err := a.Open(ctx, bare); err != nil {
		t.Fatal(err)
	}
	edits := func() []Edit {
		return []Edit{
			bump(),
			{Path: "app.gradle", Scope: "same", Line: 3, LineText: "    versionCode 40", Find: "40", Replace: "41"},
			{Path: "README", Scope: "same", Line: 1, LineText: "hi", Find: "hi", Replace: "hello"},
		}
	}
	plan, err := a.Preview(ctx, edits(), true, all)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range plan.Items {
		if changes := len(it.Files) > 0; changes != (it.Branch == "main" || it.Branch == "twin") {
			t.Fatalf("a branch lacking a line should be left whole: %+v", it)
		}
	}
	// moved has the version name and README but no version code.
	plan, err = a.Preview(ctx, edits(), false, []string{"main", "moved"})
	if err != nil {
		t.Fatal(err)
	}
	if m := plan.Items[1]; len(m.Files) != 2 || len(m.Missing) != 1 || m.Missing[0].Line != 3 {
		t.Fatalf("%+v", m)
	}
	r, err := a.CommitAndPush(ctx, plan.ID, []string{"main", "moved"}, "Several")
	if err != nil || !r[0].OK || !r[1].OK {
		t.Fatalf("%+v %v", r, err)
	}
	if got := git(t, bare, "show", "main:app.gradle"); got != "android {\n    versionName \"3.0.2\"\n    versionCode 41\n}" {
		t.Fatal(got)
	}
	for _, b := range []string{"main", "moved"} {
		if git(t, bare, "show", b+":README") != "hello" || git(t, bare, "rev-list", "--count", b+"~1.."+b) != "1" {
			t.Fatal(b)
		}
	}
	plan, err = a.Preview(ctx, edits(), true, []string{"main"})
	if err != nil || plan.Items[0].Reason != alreadyDone {
		t.Fatalf("%+v %v", plan, err)
	}
}

func TestRemovingLines(t *testing.T) {
	src := "a\n  b\nc b\nb"
	for name, c := range map[string]struct {
		edit         Edit
		want, reason string
	}{
		"same line":           {Edit{Scope: "same", LineText: "b"}, "a\nc b\n", ""},
		"by number":           {Edit{Scope: "line", Line: 2, LineText: "b"}, "a\nc b\nb", ""},
		"number has moved":    {Edit{Scope: "line", Line: 1, LineText: "b"}, src, "that line is different here"},
		"containing the text": {Edit{Scope: "all", Find: "b"}, "a\n", ""},
		"not there":           {Edit{Scope: "same", LineText: "zzz"}, src, nothingToRemove},
	} {
		c.edit.Path, c.edit.Remove = "f", true
		if err := c.edit.validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		got, _, reasons, err := applyEdits(src, []*Edit{&c.edit})
		if err != nil || got != c.want || reasons[0] != c.reason {
			t.Errorf("%s: %q %q %v", name, got, reasons, err)
		}
	}
	if _, _, _, err := applyEdits("a 1\n", []*Edit{{Scope: "same", LineText: "a 1", Remove: true}, {Scope: "same", LineText: "a 1", Find: "1", Replace: "2"}}); err == nil {
		t.Error("removing and editing one line should be refused")
	}
}

func TestRemoveAndReplaceTogether(t *testing.T) {
	root, bare, _ := fixture(t)
	a := newApp(t, root)
	if err := a.Open(ctx, bare); err != nil {
		t.Fatal(err)
	}
	// moved never had the version code, so for it there is just less to do.
	edits := []Edit{bump(), {Path: "app.gradle", Scope: "same", Line: 3, LineText: "    versionCode 40", Remove: true}}
	plan, err := a.Preview(ctx, edits, true, []string{"main", "moved"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := a.CommitAndPush(ctx, plan.ID, []string{"main", "moved"}, "x")
	if err != nil || len(r) != 2 || !r[0].OK || !r[1].OK {
		t.Fatalf("%+v %v", r, err)
	}
	if got := git(t, bare, "show", "main:app.gradle"); got != "android {\n    versionName \"3.0.2\"\n}" {
		t.Fatal(got)
	}
}

func TestSearch(t *testing.T) {
	root, bare, work := fixture(t)
	git(t, work, "checkout", "-q", "main")
	odd := "sp ace/\u00e9 \"q\".txt"
	os.MkdirAll(filepath.Join(work, "sp ace"), 0o755)
	write(t, filepath.Join(work, odd), "was 3.0.1 or 3x0x1\nkeep\n")
	write(t, filepath.Join(work, "run.sh"), "echo 3.0.1\n")
	os.Chmod(filepath.Join(work, "run.sh"), 0o755)
	write(t, filepath.Join(work, "logo.bin"), "\x00 3.0.1")
	os.Symlink("3.0.1", filepath.Join(work, "link"))
	git(t, work, "add", ".")
	git(t, work, "commit", "-qm", "More")
	git(t, work, "push", "-q", bare, "main")
	a := newApp(t, root)
	if err := a.Open(ctx, bare); err != nil {
		t.Fatal(err)
	}
	files := func(p *Plan, i int) string {
		var out []string
		for _, f := range p.Items[i].Files {
			out = append(out, f.Path)
		}
		return strings.Join(out, "|")
	}
	plan, err := a.PreviewSearch(ctx, Search{Find: "3.0.1", Replace: "3.0.2", Files: "*.gradle, sp ace/"}, []string{"main", "nofile"})
	if err != nil || files(plan, 0) != "app.gradle|"+odd || plan.Items[1].Reason == "" {
		t.Fatalf("%+v %v", plan, err)
	}
	plan, err = a.PreviewSearch(ctx, Search{Find: "3.0.1", Replace: "3.0.2"}, []string{"main", "moved", "other"})
	if err != nil || files(plan, 0) != "app.gradle|run.sh|"+odd || files(plan, 1) != "app.gradle" || files(plan, 2) != "" {
		t.Fatalf("%+v %v", plan, err)
	}
	if r, err := a.CommitAndPush(ctx, plan.ID, []string{"main", "moved", "other"}, "x"); err != nil || len(r) != 2 || !r[0].OK || !r[1].OK {
		t.Fatalf("%+v %v", r, err)
	}
	if got := git(t, bare, "show", "main:"+odd); got != "was 3.0.2 or 3x0x1\nkeep" {
		t.Fatal(got)
	}
	if got := git(t, bare, "ls-tree", "main", "run.sh"); !strings.HasPrefix(got, "100755") {
		t.Fatal(got)
	}
	plan, err = a.PreviewSearch(ctx, Search{Find: "3.0.2", Remove: true, Files: "**/*.txt"}, []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := a.CommitAndPush(ctx, plan.ID, []string{"main"}, "x"); err != nil || !r[0].OK {
		t.Fatalf("%+v %v", r, err)
	}
	if got := git(t, bare, "show", "main:"+odd); got != "keep" {
		t.Fatal(got)
	}
	for _, q := range []Search{{}, {Find: " ", Remove: true}, {Find: "a", Replace: "a"}} {
		if _, err := a.PreviewSearch(ctx, q, []string{"main"}); err == nil {
			t.Errorf("%+v was accepted", q)
		}
	}
}

func TestTheme(t *testing.T) {
	a := newApp(t, t.TempDir())
	srv := NewServer(a, "127.0.0.1:1", func() {})
	call := func(srv *Server, method, path, body string) string {
		req := httptest.NewRequest(method, "http://127.0.0.1:1"+path, strings.NewReader(body))
		req.Header.Set("X-Branchwide-Token", srv.token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	if got := call(srv, "POST", "/api/theme", `{"theme":"\"><script>"}`); !strings.Contains(got, "unknown theme") {
		t.Fatal(got)
	}
	call(srv, "POST", "/api/theme", `{"theme":"dark"}`)
	settings, err := loadSettings(a.settings.path)
	if err != nil {
		t.Fatal(err)
	}
	a.settings = settings
	if got := call(NewServer(a, "127.0.0.1:1", func() {}), "GET", "/", ""); !strings.Contains(got, `<html data-theme="dark" lang`) {
		t.Fatal(got[:80])
	}
}

func TestLegalFilesAreServed(t *testing.T) {
	srv := NewServer(newApp(t, t.TempDir()), "127.0.0.1:1", func() {})
	get := func(path string) (int, string) {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1:1"+path, nil))
		return rec.Code, rec.Body.String()
	}
	_, page := get("/")
	if !strings.Contains(page, "<h1>"+appName+"</h1>") || strings.Contains(page, "{{") {
		t.Error("the name isn't filled in")
	}
	links := regexp.MustCompile(`licenses/[a-z-]+\.txt`).FindAllString(page, -1)
	if len(links) != 5 {
		t.Fatal(links)
	}
	for _, link := range links {
		if code, body := get("/" + link); code != 200 || !strings.Contains(body, "Copyright") {
			t.Errorf("%s: %d", link, code)
		}
	}
}

func TestRunningFile(t *testing.T) {
	a := newApp(t, t.TempDir())
	f := newRunningFile(a.configDir)
	if got := f.find(); got != "" {
		t.Fatal(got)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	web := NewServer(a, ln.Addr().String(), func() {})
	web.mu.Lock() // as during a long push
	srv := &http.Server{Handler: web}
	go srv.Serve(ln)
	if err := f.write(web.URL()); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(f.path); info.Mode().Perm() != 0o600 {
		t.Error("others can read the token")
	}
	if got := f.find(); got != web.URL() {
		t.Fatalf("%q", got)
	}
	old := buildID
	buildID = "newer"
	// The handler reads the same variable, so it is the server's answer that
	// has to differ from what the file's reader expects.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, old) }))
	defer other.Close()
	f.write(other.URL + "/#x")
	if got := f.find(); got != "" {
		t.Error("another build was reused")
	}
	buildID = old
	f.write(web.URL())
	f.remove("http://127.0.0.1:1/#someone-else")
	if f.find() == "" {
		t.Error("removed another copy's file")
	}
	srv.Close()
	if got := f.find(); got != "" {
		t.Error("a copy that has stopped was reused")
	}
}
