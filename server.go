package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"html"
	"io/fs"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed web
var webFiles embed.FS

//go:embed LICENSE
var license []byte

// Server is the local page.
// Other sites open in the same browser can reach 127.0.0.1 too
// Hence, every API call needs the token that only our page was
// given, and the Host check stops a hostile domain from pointing
// itself there.. .. smurt
type Server struct {
	mu    sync.Mutex // the app does one thing at a time
	app   *App
	host  string
	token string
	quit  func()
	mux   *http.ServeMux
	theme atomic.Value
}

const tokenHeader = "X-Branchwide-Token"

type none struct{}

type publicCredential struct {
	Kind     string `json:"kind"`
	Host     string `json:"host"`
	Username string `json:"username"`
	Service  string `json:"service"`
	Detected string `json:"detected"`
}

type state struct {
	URL         string             `json:"url"`
	Kind        string             `json:"kind"`
	Host        string             `json:"host"`
	Default     string             `json:"defaultBranch"`
	Branches    []Branch           `json:"branches"`
	Name        string             `json:"name"`
	Email       string             `json:"email"`
	Remember    bool               `json:"remember"`
	Credentials []publicCredential `json:"credentials"`
	SavedAt     string             `json:"savedAt"`
	Installed   bool               `json:"installed"`
	Problem     string             `json:"problem"`
	CI          CIStatus           `json:"ci"`
	Needs       map[string]string  `json:"needs"`
	Limits      map[string]string  `json:"limits"`
}

func NewServer(app *App, host string, quit func()) *Server {
	s := &Server{app: app, host: host, token: rand.Text(), quit: quit, mux: http.NewServeMux()}
	files, err := fs.Sub(webFiles, "web")
	if err != nil {
		panic(err)
	}
	index, err := fs.ReadFile(files, "index.html")
	if err != nil {
		panic(err)
	}
	index = bytes.ReplaceAll(index, []byte("{{name}}"), []byte(html.EscapeString(appName)))
	s.theme.Store(app.settings.Theme)
	s.mux.Handle("GET /", http.FileServerFS(files))
	// Not an API call, as those wait their turn behind a long fetch or push.
	s.mux.HandleFunc("GET /build", func(w http.ResponseWriter, r *http.Request) {
		if !s.authorised(r) {
			http.Error(w, "missing or wrong token", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(buildID))
	})
	s.mux.HandleFunc("GET /licenses/branchwide.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(license)
	})
	// The theme goes into the page itself; stops flashing
	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		tag := `<html data-theme="` + s.theme.Load().(string) + `"`
		_, _ = w.Write(bytes.Replace(index, []byte("<html"), []byte(tag), 1))
	})

	api(s, "state", func(ctx context.Context, _ none) (any, error) { return s.state(), nil })
	api(s, "identity", func(ctx context.Context, in struct{ Name, Email string }) (any, error) {
		app.settings.Name, app.settings.Email = in.Name, in.Email
		return s.saved()
	})
	api(s, "theme", func(ctx context.Context, in struct{ Theme string }) (any, error) {
		if in.Theme != "" && in.Theme != "light" && in.Theme != "dark" {
			return nil, errors.New("unknown theme")
		}
		app.settings.Theme = in.Theme
		s.theme.Store(in.Theme)
		return true, app.settings.save()
	})
	api(s, "remember", func(ctx context.Context, in struct{ Remember bool }) (any, error) {
		app.settings.Remember = in.Remember
		return s.saved()
	})
	api(s, "credential", func(ctx context.Context, in Credential) (any, error) {
		if err := app.settings.setCredential(in); err != nil {
			return nil, err
		}
		app.detect(ctx, &app.settings.Credentials[len(app.settings.Credentials)-1])
		return s.saved()
	})
	api(s, "service", func(ctx context.Context, in struct{ Host, Service string }) (any, error) {
		if !validService(in.Service) {
			return nil, errors.New("unknown type of host")
		}
		for i := range app.settings.Credentials {
			if c := &app.settings.Credentials[i]; c.Kind == "https" && c.Host == in.Host {
				c.Service = in.Service
				app.detect(ctx, c)
			}
		}
		return s.saved()
	})
	api(s, "forget", func(ctx context.Context, in struct{ Kind, Host string }) (any, error) {
		app.settings.removeCredential(in.Kind, in.Host)
		return s.saved()
	})
	api(s, "open", func(ctx context.Context, in struct{ URL string }) (any, error) {
		if err := app.Open(ctx, in.URL); err != nil {
			return nil, err
		}
		return s.state(), nil
	})
	api(s, "files", func(ctx context.Context, in struct{ Branch string }) (any, error) {
		return app.Files(ctx, in.Branch)
	})
	api(s, "file", func(ctx context.Context, in struct{ Branch, Path string }) (any, error) {
		return app.File(ctx, in.Branch, in.Path)
	})
	api(s, "preview", func(ctx context.Context, in struct {
		Edits    []Edit
		NeedAll  bool
		Branches []string
	}) (any, error) {
		return planned(app.Preview(ctx, in.Edits, in.NeedAll, in.Branches))
	})
	api(s, "search", func(ctx context.Context, in struct {
		Search   Search
		Branches []string
	}) (any, error) {
		return planned(app.PreviewSearch(ctx, in.Search, in.Branches))
	})
	// Closing the tab cancels a request's context. Pushes must not stop
	// halfway for that, so these two run on without it
	api(s, "commit", func(ctx context.Context, in struct {
		ID       int64
		Branches []string
		Message  string
	}) (any, error) {
		return s.pushed(app.CommitAndPush(context.WithoutCancel(ctx), in.ID, in.Branches, in.Message))
	})
	api(s, "squash", func(ctx context.Context, in struct {
		Branches   []string
		AddMessage bool
		DeleteRuns bool
	}) (any, error) {
		return s.pushed(app.Squash(context.WithoutCancel(ctx), in.Branches, in.AddMessage, in.DeleteRuns))
	})
	api(s, "squash-check", func(ctx context.Context, in struct{ Branches []string }) (any, error) {
		return app.SquashCheck(ctx, in.Branches)
	})
	api(s, "install", func(ctx context.Context, _ none) (any, error) { return install() })
	api(s, "quit", func(ctx context.Context, _ none) (any, error) {
		quit()
		return true, nil
	})
	return s
}

// URL carries the token after the #, which browsers never send to a server
func (s *Server) URL() string { return "http://" + s.host + "/#" + s.token }

func (s *Server) state() state {
	a := s.app
	out := state{URL: a.remote.URL, Kind: a.remote.Kind, Host: a.remote.Host, Default: a.def, Branches: a.branches,
		Name: a.settings.Name, Email: a.settings.Email, Remember: a.settings.Remember,
		Credentials: []publicCredential{}, SavedAt: a.settings.path, Needs: tokenNeeds, Limits: limits,
		Installed: isInstalledCopy(), Problem: missingGit()}
	_, out.CI = a.forge()
	for _, c := range a.settings.Credentials {
		out.Credentials = append(out.Credentials, publicCredential{c.Kind, c.Host, c.Username, c.Service, c.Detected})
	}
	return out
}

func (s *Server) saved() (any, error) {
	if err := s.app.settings.save(); err != nil {
		return nil, err
	}
	return s.state(), nil
}

func planned(plan *Plan, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": plan.ID, "items": plan.Items}, nil
}

func (s *Server) pushed(results []Result, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return map[string]any{"results": results, "state": s.state()}, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != s.host {
		http.Error(w, "wrong host", http.StatusForbidden)
		return
	}
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	s.mux.ServeHTTP(w, r)
}

func (s *Server) authorised(r *http.Request) bool {
	return subtle.ConstantTimeCompare([]byte(r.Header.Get(tokenHeader)), []byte(s.token)) == 1
}

func api[In any](s *Server, name string, fn func(context.Context, In) (any, error)) {
	s.mux.HandleFunc("POST /api/"+name, func(w http.ResponseWriter, r *http.Request) {
		if !s.authorised(r) {
			http.Error(w, "missing or wrong token", http.StatusForbidden)
			return
		}
		var in In
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&in); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		type answer struct {
			Data     any    `json:"data,omitempty"`
			Error    string `json:"error,omitempty"`
			AuthKind string `json:"authKind,omitempty"`
			AuthHost string `json:"authHost,omitempty"`
		}
		done := make(chan answer, 1)
		go func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			data, err := fn(r.Context(), in)
			if err == nil {
				done <- answer{Data: data}
				return
			}
			out := answer{Error: err.Error()}
			var auth *AuthError
			if errors.As(err, &auth) {
				out.AuthKind, out.AuthHost = auth.Kind, auth.Host
			}
			done <- out
		}()

		// Browsers drop a request that stays silent for a few minutes, which a
		// first clone can. Newlines ahead of JSON are harmless and keep it
		// open, at the price of always answering 200, which I'm OK with
		w.Header().Set("Content-Type", "application/json")
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			select {
			case out := <-done:
				_ = json.NewEncoder(w).Encode(out)
				return
			case <-tick.C:
				_, _ = w.Write([]byte("\n"))
				_ = http.NewResponseController(w).Flush()
			}
		}
	})
}
