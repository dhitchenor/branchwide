package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

type Credential struct {
	Kind       string `json:"kind"` // "https" or "ssh"
	Host       string `json:"host"`
	Username   string `json:"username,omitempty"`
	Token      string `json:"token,omitempty"`
	Key        string `json:"key,omitempty"`
	Passphrase string `json:"passphrase,omitempty"`

	// What the host runs: Service if chosen, otherwise Detected.
	Service  string `json:"service,omitempty"`
	Detected string `json:"detected,omitempty"`
}

type Settings struct {
	Name        string       `json:"name"`
	Email       string       `json:"email"`
	Remember    bool         `json:"remember"`
	Theme       string       `json:"theme,omitempty"` // "light", "dark" or empty for automatic
	Credentials []Credential `json:"credentials,omitempty"`

	path string
}

func loadSettings(path string) (*Settings, error) {
	s := &Settings{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, errors.New("could not read " + path + ": " + err.Error())
	}
	return s, nil
}

func (s *Settings) save() error {
	out := *s
	if !s.Remember {
		out.Credentials = nil
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	// CreateTemp makes the file 0600, and the rename keeps a crash from
	// leaving a half-written file behind.
	f, err := os.CreateTemp(filepath.Dir(s.path), "settings-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path)
}

func (s *Settings) setCredential(c Credential) error {
	c.Host = strings.ToLower(strings.TrimSpace(c.Host))
	c.Username = strings.TrimSpace(c.Username)
	c.Token = strings.TrimSpace(c.Token)
	if c.Host == "" || strings.ContainsAny(c.Host, "/@ \t") {
		return errors.New("enter just the host name, for example codeberg.org")
	}
	if !validService(c.Service) {
		return errors.New("unknown type of host")
	}
	c.Detected = ""
	switch c.Kind {
	case "https":
		if c.Username == "" || c.Token == "" {
			return errors.New("enter both a username and an access token")
		}
		if strings.ContainsAny(c.Username+c.Token, "\r\n") {
			return errors.New("the username and token must each be a single line")
		}
		c.Key, c.Passphrase = "", ""
	case "ssh":
		key := strings.TrimSpace(strings.ReplaceAll(c.Key, "\r\n", "\n"))
		if !strings.HasPrefix(key, "-----BEGIN") || !strings.Contains(key, "PRIVATE KEY-----") {
			return errors.New("that isn't a private key: it should start with -----BEGIN ... PRIVATE KEY-----")
		}
		c.Key = key + "\n" // OpenSSH rejects a key file with no final newline
		c.Username, c.Token, c.Service = "", "", ""
	default:
		return errors.New("unknown credential type")
	}
	s.removeCredential(c.Kind, c.Host)
	s.Credentials = append(s.Credentials, c)
	return nil
}

func (s *Settings) removeCredential(kind, host string) {
	kept := s.Credentials[:0]
	for _, c := range s.Credentials {
		if c.Kind != kind || c.Host != host {
			kept = append(kept, c)
		}
	}
	s.Credentials = kept
}

func (s *Settings) credentialFor(r Remote) *Credential {
	find := func(host string) *Credential {
		for i := range s.Credentials {
			if s.Credentials[i].Kind == r.Kind && s.Credentials[i].Host == host {
				return &s.Credentials[i]
			}
		}
		return nil
	}
	if c := find(r.Host); c != nil || r.Kind != "ssh" {
		return c
	}
	return find(r.hostname())
}
