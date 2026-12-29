package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Closing the browser tab leaves the program running, so starting it again
// should bring that copy back instead of adding another. The running copy
// keeps its address in a file; like the settings, only this user can read it.
type runningFile struct{ path string }

func newRunningFile(configDir string) runningFile {
	return runningFile{filepath.Join(configDir, "running")}
}

// find returns the address of a running copy of this same build. A different
// build is left out, as after an update the new one is what's wanted.
func (f runningFile) find() string {
	data, err := os.ReadFile(f.path)
	if err != nil {
		return ""
	}
	address := string(data)
	base, token, ok := strings.Cut(address, "#")
	if !ok || !strings.HasPrefix(base, "http://127.0.0.1:") {
		return ""
	}
	req, err := http.NewRequest("GET", base+"build", nil)
	if err != nil {
		return ""
	}
	req.Header.Set(tokenHeader, token)
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if resp.StatusCode != http.StatusOK || string(body) != buildID {
		return ""
	}
	return address
}

func (f runningFile) write(address string) error {
	os.Remove(f.path) // WriteFile would keep the permissions of an old file
	return os.WriteFile(f.path, []byte(address), 0o600)
}

func (f runningFile) remove(address string) {
	if data, err := os.ReadFile(f.path); err == nil && string(data) == address {
		os.Remove(f.path)
	}
}

// buildID is read at startup, since the file may be replaced while running.
// The version alone won't do: every local build is called "dev".
var buildID = func() string {
	self, err := os.Executable()
	if err != nil {
		return version
	}
	info, err := os.Stat(self)
	if err != nil {
		return version
	}
	return fmt.Sprintf("%s %d %d", version, info.Size(), info.ModTime().UnixNano())
}()
