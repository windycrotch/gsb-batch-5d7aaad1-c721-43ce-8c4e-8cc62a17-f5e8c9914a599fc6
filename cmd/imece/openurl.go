package main

import (
	osexec "os/exec"
	"runtime"
)

// openURL opens a URL in the user's browser; tests replace it.
var openURL = func(url string) error {
	var cmd *osexec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = osexec.Command("open", url)
	case "windows":
		cmd = osexec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = osexec.Command("xdg-open", url)
	}
	return cmd.Start()
}
