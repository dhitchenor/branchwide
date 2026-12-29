//go:build !windows && !darwin

package main

import (
	"embed"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

//go:embed desktop/branchwide.desktop desktop/branchwide.svg desktop/branchwide.png
var desktopFiles embed.FS

const whereToFind = "Look for it in your applications menu."

func setAside(string) error { return nil }

func programPath() (string, error) {
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".local", "bin", "branchwide"), err
}

func dataDir() (string, error) {
	if dir := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(dir) {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".local", "share"), err
}

func launcherFiles(data string) map[string]string {
	icons := filepath.Join(data, "icons", "hicolor")
	return map[string]string{
		filepath.Join(data, "applications", "branchwide.desktop"):  "desktop/branchwide.desktop",
		filepath.Join(icons, "scalable", "apps", "branchwide.svg"): "desktop/branchwide.svg",
		filepath.Join(icons, "256x256", "apps", "branchwide.png"):  "desktop/branchwide.png",
	}
}

func addLaunchers(program string) error {
	data, err := dataDir()
	if err != nil {
		return err
	}
	for to, from := range launcherFiles(data) {
		content, err := desktopFiles.ReadFile(from)
		if err != nil {
			return err
		}
		if strings.HasSuffix(to, ".desktop") {
			// The full path, as ~/.local/bin isn't on every desktop's PATH.
			text := strings.Replace(string(content), "Exec=branchwide\n", "Exec="+quoteExec(program)+"\n", 1)
			content = []byte(strings.Replace(text, "Name=Branchwide\n", "Name="+appName+"\n", 1))
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(to, content, 0o644); err != nil {
			return err
		}
	}
	refreshMenus(data)
	return nil
}

// quoteExec follows the desktop entry specification, where the value is
// unescaped once as a string and then again inside the quotes.
func quoteExec(path string) string {
	path = strings.NewReplacer(`\`, `\\\\`, `"`, `\\"`, "`", "\\\\`", `$`, `\\$`, `%`, `%%`).Replace(path)
	return `"` + path + `"`
}

func removeAll(program string) error {
	data, err := dataDir()
	if err != nil {
		return err
	}
	var problems []error
	for file := range launcherFiles(data) {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			problems = append(problems, err)
		}
	}
	problems = append(problems, os.Remove(program))
	refreshMenus(data)
	return errors.Join(problems...)
}

// refreshMenus speeds up what desktops do by themselves sooner or later, so it
// doesn't matter if these programs are missing.
func refreshMenus(data string) {
	_ = exec.Command("update-desktop-database", filepath.Join(data, "applications")).Run()
	_ = exec.Command("gtk-update-icon-cache", "-q", "-t", "-f", filepath.Join(data, "icons", "hicolor")).Run()
}
