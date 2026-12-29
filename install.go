package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// Installing is for the current user only, so it never needs administrator
// rights. Each system's own part is in install_*.go, which provides:
//
//	programPath() (string, error)       where the program is installed
//	addLaunchers(program string) error  menu entries, shortcuts and icons
//	removeAll(program string) error     the reverse, program included

func install() (string, error) {
	program, err := programPath()
	if err != nil {
		return "", err
	}
	if !runningFrom(program) {
		if err := copyProgram(program); err != nil {
			return "", err
		}
	}
	if err := addLaunchers(program); err != nil {
		return "", err
	}
	return appName + " is installed. " + whereToFind + " You can delete the copy you downloaded.", nil
}

func uninstall() (string, error) {
	program, err := programPath()
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(program); errors.Is(err, os.ErrNotExist) {
		return "", errors.New(appName + " isn't installed")
	}
	if err := removeAll(program); err != nil {
		return "", err
	}
	message := appName + " is uninstalled."
	if dir, err := os.UserConfigDir(); err == nil {
		message += " Your settings are still in " + filepath.Join(dir, "branchwide") + ", with any logins you chose to remember."
	}
	return message, nil
}

func runningFrom(program string) bool {
	self, err := os.Executable()
	if err != nil {
		return false
	}
	a, errA := os.Stat(self)
	b, errB := os.Stat(program)
	return errA == nil && errB == nil && os.SameFile(a, b)
}

func isInstalledCopy() bool {
	program, err := programPath()
	return err == nil && runningFrom(program)
}

func copyProgram(to string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	in, err := os.Open(self)
	if err != nil {
		return err
	}
	defer in.Close()
	dir := filepath.Dir(to)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	out, err := os.CreateTemp(dir, ".branchwide-*")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	_, err = io.Copy(out, in)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(out.Name(), 0o755)
	}
	if err != nil {
		return err
	}
	// The old version may be running. Windows won't overwrite a running
	// program, but it does let it be moved.
	if err := setAside(to); err != nil {
		return err
	}
	return os.Rename(out.Name(), to)
}
