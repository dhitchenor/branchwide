package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

type Remote struct {
	Kind string // "https", "ssh" or "other"
	URL  string
	Host string // includes the port when the address has one
}

func (r Remote) hostname() string {
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		return h
	}
	return r.Host
}

var scpAddress = regexp.MustCompile(`^(?:([^@/\s]+)@)?([^:/\s]{2,}):([^\s].*)$`)

func parseRemote(raw string) (Remote, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return Remote{}, errors.New("enter a repository address")
	}
	if strings.HasPrefix(raw, "-") {
		return Remote{}, errors.New("a repository address can't start with a dash")
	}
	needUser := errors.New("SSH addresses need a user, for example git@codeberg.org:me/project.git")
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return Remote{}, errors.New("that repository address isn't valid")
		}
		host := strings.ToLower(u.Host)
		if _, hasPassword := u.User.Password(); hasPassword {
			return Remote{}, errors.New("leave the password out of the address and add it under Credentials")
		}
		switch u.Scheme {
		case "https":
			if host == "" {
				return Remote{}, errors.New("that address has no host name")
			}
			u.User = nil // the username comes from the stored credential
			return Remote{Kind: "https", URL: u.String(), Host: host}, nil
		case "ssh":
			if u.User == nil || strings.HasPrefix(u.User.Username(), "-") {
				return Remote{}, needUser
			}
			if host == "" || strings.HasPrefix(host, "-") {
				return Remote{}, errors.New("that address has no host name")
			}
			return Remote{Kind: "ssh", URL: raw, Host: host}, nil
		case "http", "git", "file":
			return Remote{Kind: "other", URL: raw, Host: host}, nil
		}
		return Remote{}, fmt.Errorf("%s:// addresses aren't supported", u.Scheme)
	}
	if info, err := os.Stat(raw); err == nil && info.IsDir() {
		abs, err := filepath.Abs(raw)
		return Remote{Kind: "other", URL: abs}, err
	}
	if m := scpAddress.FindStringSubmatch(raw); m != nil {
		if m[1] == "" {
			return Remote{}, needUser
		}
		return Remote{Kind: "ssh", URL: raw, Host: strings.ToLower(m[2])}, nil
	}
	return Remote{}, errors.New("that isn't a repository address or a folder on this computer")
}

const (
	askpassEnv     = "BRANCHWIDE_ASKPASS"
	askpassHost    = "BRANCHWIDE_ASKPASS_HOST"
	askpassUser    = "BRANCHWIDE_ASKPASS_USER"
	askpassSecret  = "BRANCHWIDE_ASKPASS_SECRET"
	askpassKindSSH = "ssh"
)

var promptURL = regexp.MustCompile(`'(https?://[^']+)'`)

// askpass answers one login prompt from git or ssh. The host in the prompt is
// checked so that a server which redirects elsewhere can't collect the token.
func askpass() int {
	if len(os.Args) < 2 {
		return 1
	}
	prompt := os.Args[1]
	if os.Getenv(askpassEnv) == askpassKindSSH {
		if !strings.Contains(strings.ToLower(prompt), "passphrase") {
			return 1
		}
		fmt.Println(os.Getenv(askpassSecret))
		return 0
	}
	m := promptURL.FindStringSubmatch(prompt)
	if m == nil {
		return 1
	}
	u, err := url.Parse(m[1])
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, os.Getenv(askpassHost)) {
		return 1
	}
	if strings.HasPrefix(prompt, "Username") {
		fmt.Println(os.Getenv(askpassUser))
	} else {
		fmt.Println(os.Getenv(askpassSecret))
	}
	return 0
}

// AuthError tells the page to offer the credentials form for Host.
type AuthError struct {
	Kind, Host, Msg string
}

func (e *AuthError) Error() string { return e.Msg }

// session runs git with only the login entered in the app. The computer's own
// git settings, saved logins, .netrc and SSH keys are all kept out.
type session struct {
	dir    string // bare repository
	tmp    string
	remote Remote
	hasKey bool
	env    []string
}

func newSession(dir, configDir, tmpRoot string, r Remote, cred *Credential) (*session, error) {
	tmp, err := os.MkdirTemp(tmpRoot, "git-")
	if err != nil {
		return nil, err
	}
	s := &session{dir: dir, tmp: tmp, remote: r, hasKey: cred != nil}
	if err := s.setup(configDir, cred); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *session) Close() { os.RemoveAll(s.tmp) }

func (s *session) setup(configDir string, cred *Credential) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	home := filepath.Join(s.tmp, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		return err
	}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		name = strings.ToUpper(name)
		switch {
		case name == "GIT_EXEC_PATH", name == "GIT_SSL_CAINFO", name == "GIT_SSL_CAPATH":
		case strings.HasPrefix(name, "GIT_"), strings.HasPrefix(name, "SSH_"),
			name == "HOME", name == "XDG_CONFIG_HOME", name == "LC_ALL", name == "LANGUAGE":
			continue
		}
		s.env = append(s.env, kv)
	}
	s.env = append(s.env,
		"HOME="+home,
		"XDG_CONFIG_HOME="+home,
		"LC_ALL=C", // error messages are matched in explain()
		"GIT_TERMINAL_PROMPT=0",
		"GIT_LITERAL_PATHSPECS=1",
		"GIT_ALLOW_PROTOCOL=https:http:ssh:git:file",
		"GIT_ASKPASS="+self,
		"SSH_ASKPASS="+self,
		"SSH_ASKPASS_REQUIRE=force",
	)
	if runtime.GOOS == "windows" {
		s.env = append(s.env, "USERPROFILE="+home)
	} else {
		// Git for Windows keeps its TLS certificate location in the system
		// config, so there it has to stay readable
		s.env = append(s.env, "GIT_CONFIG_NOSYSTEM=1")
	}

	ssh := []string{"ssh", "-F", "none",
		"-o", "IdentitiesOnly=yes",
		"-o", "IdentityAgent=none",
		"-o", "PreferredAuthentications=publickey",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", `UserKnownHostsFile="` + filepath.ToSlash(filepath.Join(configDir, "known_hosts")) + `"`,
	}
	key := "none"
	kind := s.remote.Kind
	if cred != nil && kind == "ssh" {
		key = filepath.Join(s.tmp, "key")
		if err := os.WriteFile(key, []byte(cred.Key), 0o600); err != nil {
			return err
		}
		s.env = append(s.env, askpassSecret+"="+cred.Passphrase)
	}
	if cred != nil && kind == "https" {
		s.env = append(s.env, askpassHost+"="+cred.Host, askpassUser+"="+cred.Username, askpassSecret+"="+cred.Token)
	}
	if kind != "ssh" {
		kind = "https"
	}
	ssh = append(ssh, "-o", `IdentityFile="`+filepath.ToSlash(key)+`"`)
	for i, arg := range ssh {
		ssh[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
	}
	s.env = append(s.env, askpassEnv+"="+kind, "GIT_SSH_COMMAND="+strings.Join(ssh, " "))
	return nil
}

type gitError struct{ stderr string }

func (e *gitError) Error() string {
	msg := strings.TrimSpace(e.stderr)
	if msg == "" {
		return "git failed without saying why"
	}
	return msg
}

type call struct {
	env   []string
	stdin string
}

func (s *session) run(ctx context.Context, args ...string) (string, error) {
	return s.runWith(ctx, call{}, args...)
}

func (s *session) runWith(ctx context.Context, c call, args ...string) (string, error) {
	full := append([]string{
		"--git-dir=" + s.dir,
		"-c", "credential.helper=",
		"-c", "gc.autoDetach=false",
		"-c", "maintenance.autoDetach=false",
	}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = s.tmp
	cmd.Env = append(append([]string{}, s.env...), c.env...)
	cmd.Stdin = strings.NewReader(c.stdin)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return "", err
		}
		return out.String(), &gitError{errOut.String()}
	}
	return out.String(), nil
}

// explain turns a failed network command into something the page can act on.
func (s *session) explain(err error) error {
	var g *gitError
	if !errors.As(err, &g) {
		return err
	}
	auth := func(msg string) error {
		return &AuthError{Kind: s.remote.Kind, Host: s.remote.Host, Msg: msg}
	}
	has := func(parts ...string) bool {
		for _, p := range parts {
			if strings.Contains(g.stderr, p) {
				return true
			}
		}
		return false
	}
	switch {
	case has("REMOTE HOST IDENTIFICATION HAS CHANGED"):
		return fmt.Errorf("%s is presenting a different SSH host key than last time. If you know why, remove its line from the known_hosts file in %s's settings folder", s.remote.Host, appName)
	case has("Permission denied (", "Load key", "Too many authentication failures"):
		return auth(s.remote.Host + " didn't accept that SSH key (or its passphrase is wrong)")
	case has("could not read Username", "could not read Password", "Authentication failed", "unable to read askpass"):
		if s.hasKey {
			return auth(s.remote.Host + " didn't accept that username and token")
		}
		return auth("Add a username and access token for " + s.remote.Host + ". This repository is private, doesn't exist, or needs a login for this step")
	case has("The requested URL returned error: 403"):
		return auth("The login for " + s.remote.Host + " isn't allowed to do that. Check the token has write access to repositories")
	}
	return g
}
