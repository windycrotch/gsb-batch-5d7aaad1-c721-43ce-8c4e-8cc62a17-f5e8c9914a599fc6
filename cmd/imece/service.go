package main

import (
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"strconv"
)

// appService is the background service that runs `imece app` on this machine:
// the one install.sh or install.ps1 set up, or the one of brew services.
// --attach starts it when no launcher answers.
type appService struct {
	name  string       // for the user: the label, unit or task
	start func() error // starts it; nothing happens when it runs already
}

// findService returns the imece service of this user, or false when there is
// none. Tests replace it.
var findService = func() (appService, bool) {
	home, err := os.UserHomeDir()
	if err != nil {
		return appService{}, false
	}
	switch runtime.GOOS {
	case "darwin":
		return launchdService(home)
	case "linux":
		return systemdService()
	case "windows":
		return scheduledTask()
	}
	return appService{}, false
}

// launchdService finds the LaunchAgent of install.sh or of brew services
// (sh.brew.* in new Homebrew, homebrew.mxcl.* in old).
// A service that was stopped (launchctl bootout) is not loaded: bootstrap
// loads it again, and RunAtLoad starts it. kickstart starts a loaded one
// that does not run.
func launchdService(home string) (appService, bool) {
	uid := strconv.Itoa(os.Getuid())
	for _, label := range []string{"com.imece.app", "sh.brew.imece", "homebrew.mxcl.imece"} {
		plist := filepath.Join(home, "Library", "LaunchAgents", label+".plist")
		if _, err := os.Stat(plist); err != nil {
			continue
		}
		target := "gui/" + uid + "/" + label
		return appService{name: label, start: func() error {
			if osexec.Command("launchctl", "print", target).Run() != nil {
				if out, err := osexec.Command("launchctl", "bootstrap", "gui/"+uid, plist).CombinedOutput(); err != nil {
					return fmt.Errorf("launchctl bootstrap: %v: %s", err, out)
				}
			}
			if out, err := osexec.Command("launchctl", "kickstart", target).CombinedOutput(); err != nil {
				return fmt.Errorf("launchctl kickstart: %v: %s", err, out)
			}
			return nil
		}}, true
	}
	return appService{}, false
}

// systemdService finds the user unit of install.sh or of brew services.
func systemdService() (appService, bool) {
	if _, err := osexec.LookPath("systemctl"); err != nil {
		return appService{}, false
	}
	for _, unit := range []string{"imece.service", "sh.brew.imece.service", "homebrew.imece.service"} {
		if osexec.Command("systemctl", "--user", "cat", unit).Run() != nil {
			continue
		}
		return appService{name: unit, start: func() error {
			if out, err := osexec.Command("systemctl", "--user", "start", unit).CombinedOutput(); err != nil {
				return fmt.Errorf("systemctl start: %v: %s", err, out)
			}
			return nil
		}}, true
	}
	return appService{}, false
}

// scheduledTask finds the task of install.ps1. Its action ends at once (it
// starts imece through wscript), so running it again starts the app again.
func scheduledTask() (appService, bool) {
	if osexec.Command("schtasks", "/Query", "/TN", "imece").Run() != nil {
		return appService{}, false
	}
	return appService{name: `scheduled task "imece"`, start: func() error {
		if out, err := osexec.Command("schtasks", "/Run", "/TN", "imece").CombinedOutput(); err != nil {
			return fmt.Errorf("schtasks /Run: %v: %s", err, out)
		}
		return nil
	}}, true
}
