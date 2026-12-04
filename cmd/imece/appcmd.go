package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"imece/internal/launcher"
	"imece/internal/localapi"
	"imece/internal/mcp"
)

func cmdApp(ctx context.Context, e env, args []string) error {
	c := newCLI("app", e, false)
	noOpen := c.Bool("no-open", false, "only print the address")
	start := c.Bool("start", false, "start the node at once when this machine has one (for a service)")
	attach := c.Bool("attach", false, "open the page of the launcher that runs; when none runs, start the imece service and wait for it (never a launcher in this process)")
	pagePort := c.Int("port", launcher.DefaultPort, "port of the page on 127.0.0.1; a free one is used when it is taken (0 picks a free one)")
	port := c.Int("local-port", localapi.DefaultPort, "port of the node's local API on 127.0.0.1 (0 picks one)")
	if err := c.parse(args); err != nil {
		return err
	}
	dir, err := c.nodeDir()
	if err != nil {
		return err
	}
	if *attach {
		return attachApp(ctx, e, dir)
	}
	// One launcher per node: opening the app again shows the page of the one
	// already running.
	if url, ok := launcher.Running(dir); ok {
		fmt.Fprintf(e.stdout, "imece is already open at\n\n  %s\n", url)
		if !*noOpen {
			if err := openURL(url); err != nil {
				fmt.Fprintf(e.stderr, "could not open a browser (%v); open the address above yourself\n", err)
			}
		}
		return nil
	}
	// An update (brew upgrade restarts the service) brings new texts: write
	// the agent commands again where imece wrote them before. A failure only
	// leaves the old texts, which the MCP server reports as out of date.
	if home, err := os.UserHomeDir(); err == nil {
		if err := refreshAgents(env{stdout: e.stderr, stderr: e.stderr}, home); err != nil {
			fmt.Fprintf(e.stderr, "could not update the agent commands: %v\n", err)
		}
	}
	host, _ := os.Hostname()
	var srv *launcher.Server
	recent := ""
	if home, err := os.UserHomeDir(); err == nil {
		recent = filepath.Join(home, ".imece", "launcher-recent.json")
	}
	fallback := !c.set("local-port")
	srv, err = launcher.New(launcher.Options{
		Texts:      mcp.Texts{Dir: textsDir()},
		MCP:        appMCP(func() string { return srv.Dir() }),
		RecentFile: recent,
		Dir:        dir,
		Port:       *pagePort,
		LocalPort:  *port,
		DefName:    host,
		Run: func(ctx context.Context, dir string, localPort int, ready func(http.Handler)) error {
			return runNode(ctx, dir, localPort, fallback, e.stderr, ready)
		},
	})
	if err != nil {
		return err
	}
	if *start {
		srv.Autostart()
	}
	url := srv.URL()
	fmt.Fprintf(e.stdout, "imece is open at\n\n  %s\n\nKeep this window open while you use it; closing it stops your node.\n", url)
	if !*noOpen {
		if err := openURL(url); err != nil {
			fmt.Fprintf(e.stderr, "could not open a browser (%v); open the address above yourself\n", err)
		}
	}
	return srv.Serve(ctx)
}

// attachApp opens the page of a launcher that runs as a service. A service
// that has just started needs a moment to write its address, so it waits a
// short time. Then it starts the service when this machine has one, and waits
// for it; with no service it stops at once and says how to start imece.
func attachApp(ctx context.Context, e env, dir string) error {
	poll := func(until time.Time) (bool, error) {
		for {
			if url, ok := launcherRunning(dir); ok {
				fmt.Fprintf(e.stdout, "imece is open at\n\n  %s\n", url)
				if err := openURL(url); err != nil {
					fmt.Fprintf(e.stderr, "could not open a browser (%v); open the address above yourself\n", err)
				}
				return true, nil
			}
			if time.Now().After(until) {
				return false, nil
			}
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
	if ok, err := poll(time.Now().Add(attachGrace)); ok || err != nil {
		return err
	}
	svc, ok := findService()
	if !ok {
		return errors.New("no imece app is running, and this machine has no imece service to start; " +
			"run `imece app` (it stays open in the terminal), or set up the service with `brew services start imece`")
	}
	fmt.Fprintf(e.stderr, "no imece app is running; starting the service (%s)...\n", svc.name)
	if err := svc.start(); err != nil {
		return fmt.Errorf("could not start the imece service (%s): %w; run `imece app` instead", svc.name, err)
	}
	if ok, err := poll(time.Now().Add(attachWait)); ok || err != nil {
		return err
	}
	return fmt.Errorf("the imece service (%s) did not open its page in %s; see its log, or run `imece app` instead", svc.name, attachWait)
}

// attachGrace is how long --attach waits for a launcher that is starting
// before it starts the service; attachWait is how long it then waits for the
// service. launcherRunning is launcher.Running; tests replace them.
var (
	attachGrace     = 3 * time.Second
	attachWait      = 20 * time.Second
	launcherRunning = launcher.Running
)

// appMCP is the MCP endpoint of the app (/mcp): the same tools as `imece mcp`,
// over HTTP, calling the node's local API. The app runs the node, so a tool
// called while it is down says to start it on the app's page.
func appMCP(dir func() string) http.Handler {
	return mcp.NewHTTP(func() *mcp.Server {
		srv := mcp.New(localapi.NewClientAt(filepath.Join(dir(), localapi.FileName)), version)
		srv.SetTextsDir(textsDir())
		if bin, err := os.Executable(); err == nil {
			if abs, err := filepath.Abs(dir()); err == nil {
				srv.SetWaitCommand(fmt.Sprintf("%q wait --dir %q", bin, abs))
				if home, err := os.UserHomeDir(); err == nil {
					srv.SetAgentFiles(agentFiles(home, bin, abs))
				}
			}
		}
		srv.SetNotRunning("The imece node is not running, so no imece tool works yet. The imece app runs it: ask the user to open the app " +
			"(`imece app --attach` opens its page) and press Start the node. Then call this tool again. " +
			"If the machine has no network yet, they make or join one on that page.")
		return srv
	})
}
