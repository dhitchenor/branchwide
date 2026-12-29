//go:build !windows && !darwin

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstall(t *testing.T) {
	home := filepath.Join(t.TempDir(), `odd $HOME "50%"`)
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	if _, err := uninstall(); err == nil {
		t.Error("there is nothing to uninstall yet")
	}
	for range 2 { // the second is an update
		if _, err := install(); err != nil {
			t.Fatal(err)
		}
	}
	entry, err := os.ReadFile(filepath.Join(home, ".local/share/applications/branchwide.desktop"))
	if err != nil {
		t.Fatal(err)
	}
	want := `Exec="` + filepath.Dir(home) + `/odd \\$HOME \\"50%%\\"/.local/bin/branchwide"`
	if !strings.Contains(string(entry), want+"\n") {
		t.Fatalf("%s\nwant %s", entry, want)
	}
	if info, err := os.Stat(filepath.Join(home, ".local/bin/branchwide")); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatal(info, err)
	}
	if _, err := uninstall(); err != nil {
		t.Fatal(err)
	}
	filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
		if !d.IsDir() && strings.Contains(path, "branchwide") {
			t.Error("left behind:", path)
		}
		return nil
	})
}
