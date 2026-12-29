package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const whereToFind = "Look for it in the Start menu."

func programPath() (string, error) {
	dir, err := os.UserCacheDir() // %LocalAppData%
	return filepath.Join(dir, "Programs", "branchwide", "branchwide.exe"), err
}

func setAside(program string) error {
	if _, err := os.Stat(program); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	dir, err := os.MkdirTemp("", "branchwide-old-")
	if err != nil {
		return err
	}
	return os.Rename(program, filepath.Join(dir, "branchwide.exe"))
}

// The program has a console window, which is where it says what went wrong, but
// from a shortcut it starts minimised (7).
const addScript = `
$link = Join-Path ([Environment]::GetFolderPath('Programs')) ($env:BW_NAME + '.lnk')
$shortcut = (New-Object -ComObject WScript.Shell).CreateShortcut($link)
$shortcut.TargetPath = $env:BW_PROGRAM
$shortcut.WorkingDirectory = Split-Path $env:BW_PROGRAM
$shortcut.IconLocation = $env:BW_PROGRAM + ',0'
$shortcut.Description = 'Make the same change across many branches of a git repository'
$shortcut.WindowStyle = 7
$shortcut.Save()
$key = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\branchwide'
New-Item -Path $key -Force | Out-Null
Set-ItemProperty $key DisplayName $env:BW_NAME
Set-ItemProperty $key DisplayVersion $env:BW_VERSION
Set-ItemProperty $key DisplayIcon ($env:BW_PROGRAM + ',0')
Set-ItemProperty $key InstallLocation (Split-Path $env:BW_PROGRAM)
Set-ItemProperty $key UninstallString ('"' + $env:BW_PROGRAM + '" -uninstall')
Set-ItemProperty $key NoModify 1 -Type DWord
Set-ItemProperty $key NoRepair 1 -Type DWord
`

const removeScript = `
$link = Join-Path ([Environment]::GetFolderPath('Programs')) ($env:BW_NAME + '.lnk')
if (Test-Path -LiteralPath $link) { Remove-Item -LiteralPath $link }
$key = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\branchwide'
if (Test-Path $key) { Remove-Item -Path $key }
`

func addLaunchers(program string) error { return powershell(addScript, program) }

func removeAll(program string) error {
	if err := powershell(removeScript, program); err != nil {
		return err
	}
	// A program can't delete itself while it runs, and this usually is it.
	if err := setAside(program); err != nil {
		return err
	}
	return os.Remove(filepath.Dir(program))
}

// Values go in as environment variables, so that none of them can be read as
// part of the script.
func powershell(script, program string) error {
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-Command", "$ErrorActionPreference = 'Stop'\n"+script)
	cmd.Env = append(os.Environ(), "BW_PROGRAM="+program, "BW_NAME="+appName, "BW_VERSION="+version)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("Windows wouldn't set up the shortcut: %s", strings.TrimSpace(string(out)))
	}
	return nil
}
