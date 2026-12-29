package main

import (
	"bytes"
	_ "embed"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

//go:embed desktop/branchwide.icns
var appIcon []byte

const whereToFind = "Look for it in Launchpad, or in the Applications folder inside your home folder."

func setAside(string) error { return nil }

func programPath() (string, error) {
	home, err := os.UserHomeDir()
	return filepath.Join(home, "Applications", appName+".app", "Contents", "MacOS", "branchwide"), err
}

// LSUIElement keeps it out of the Dock. It has no window of its own, so the
// Dock would show it bouncing and then as not responding.
const infoPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleName</key><string>%[1]s</string>
	<key>CFBundleDisplayName</key><string>%[1]s</string>
	<key>CFBundleIdentifier</key><string>io.github.branchwide</string>
	<key>CFBundleExecutable</key><string>branchwide</string>
	<key>CFBundleIconFile</key><string>branchwide</string>
	<key>CFBundlePackageType</key><string>APPL</string>
	<key>CFBundleShortVersionString</key><string>%[2]s</string>
	<key>CFBundleVersion</key><string>%[2]s</string>
	<key>LSUIElement</key><true/>
</dict>
</plist>
`

func addLaunchers(program string) error {
	contents := filepath.Dir(filepath.Dir(program))
	resources := filepath.Join(contents, "Resources")
	if err := os.MkdirAll(resources, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(resources, "branchwide.icns"), appIcon, 0o644); err != nil {
		return err
	}
	var name bytes.Buffer
	if err := xml.EscapeText(&name, []byte(appName)); err != nil {
		return err
	}
	plist := fmt.Sprintf(infoPlist, name.String(), version)
	if err := os.WriteFile(filepath.Join(contents, "Info.plist"), []byte(plist), 0o644); err != nil {
		return err
	}
	// A local signature covering the whole app, not only the program in it.
	return exec.Command("codesign", "--force", "--sign", "-", filepath.Dir(contents)).Run()
}

func removeAll(program string) error {
	return os.RemoveAll(filepath.Dir(filepath.Dir(filepath.Dir(program))))
}
