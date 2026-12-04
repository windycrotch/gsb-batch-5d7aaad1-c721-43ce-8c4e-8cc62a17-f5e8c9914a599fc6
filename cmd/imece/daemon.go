package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"imece/internal/localapi"
	"imece/internal/node"
	"imece/internal/p2p"
)

type setupFlags struct {
	name string
	port int
}

func (s *setupFlags) bind(c *cli) {
	host, _ := os.Hostname()
	c.StringVar(&s.name, "name", host, "this node's label")
	c.IntVar(&s.port, "port", 0, "UDP and TCP port for other members (default 9715, or any free one)")
}

func (s *setupFlags) setup() node.Setup { return node.Setup{Name: s.name, Port: s.port} }

func cmdInit(_ context.Context, e env, args []string) error {
	c := newCLI("init", e, false)
	var sf setupFlags
	sf.bind(c)
	if err := c.parse(args); err != nil {
		return err
	}
	dir, err := c.nodeDir()
	if err != nil {
		return err
	}
	secret, err := node.Init(dir, sf.setup())
	if err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "Made a new network (id %s); the node lives in %s.\n\n", secret.NetworkID(), dir)
	fmt.Fprintf(e.stdout, "Its secret, the only way in:\n\n  %s\n\n", secret)
	fmt.Fprintf(e.stdout, "Give it to each member over a channel you trust; they run `imece join` and paste it.\n")
	fmt.Fprintf(e.stdout, "Anyone who has it is a member. `imece secret` shows it again; `imece secret --new` changes it.\n")
	fmt.Fprintf(e.stdout, "Start the node with `imece node`.\n")
	return nil
}

// readSecretInput reads a secret from a file or, without one, from stdin.
// Never from the command line: that lands in the shell's history.
func readSecretInput(e env, file string) (p2p.Secret, error) {
	var text string
	if file != "" {
		raw, err := os.ReadFile(file)
		if err != nil {
			return p2p.Secret{}, err
		}
		text = string(raw)
	} else {
		fmt.Fprint(e.stderr, "network secret: ")
		line, err := bufio.NewReader(e.stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return p2p.Secret{}, err
		}
		text = line
	}
	return p2p.ParseSecret(text)
}

func cmdJoin(_ context.Context, e env, args []string) error {
	c := newCLI("join", e, false)
	var sf setupFlags
	sf.bind(c)
	file := c.String("secret-file", "", "read the network secret from this file (default: stdin)")
	if err := c.parse(args); err != nil {
		return err
	}
	if err := c.positional(0, 0); err != nil {
		return usagef("the secret is read from stdin or --secret-file, never from the command line")
	}
	dir, err := c.nodeDir()
	if err != nil {
		return err
	}
	secret, err := readSecretInput(e, *file)
	if err != nil {
		return err
	}
	if err := node.Join(dir, sf.setup(), secret); err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "Joined network %s; the node lives in %s.\nStart it with `imece node`: it finds the other members on its own.\n", secret.NetworkID(), dir)
	return nil
}

func cmdSecret(_ context.Context, e env, args []string) error {
	c := newCLI("secret", e, false)
	fresh := c.Bool("new", false, "make a new secret for this network (to shut someone out); give it to the members who stay")
	set := c.Bool("set", false, "switch to a secret another member made (read from stdin or --secret-file)")
	file := c.String("secret-file", "", "with --set: read the secret from this file")
	if err := c.parse(args); err != nil {
		return err
	}
	dir, err := c.nodeDir()
	if err != nil {
		return err
	}
	if *fresh || *set {
		errRunning := errors.New("stop the node (imece node) before changing its secret")
		if node.Running(dir) {
			return errRunning
		}
		var s p2p.Secret
		if *fresh {
			s, err = p2p.NewSecret()
		} else {
			s, err = readSecretInput(e, *file)
		}
		if err != nil {
			return err
		}
		if err := node.SetSecret(dir, s); errors.Is(err, node.ErrRunning) {
			return errRunning // it started after the check above
		} else if err != nil {
			return err
		}
		if *fresh {
			fmt.Fprintf(e.stdout, "New secret (network id %s):\n\n  %s\n\nGive it to every member who stays; each runs `imece secret --set`. Members without it are out from now on, but keep what they already received.\n", s.NetworkID(), s)
		} else {
			fmt.Fprintf(e.stdout, "Switched to network %s.\n", s.NetworkID())
		}
		return nil
	}
	s, err := node.ReadSecret(dir)
	if err != nil {
		return err
	}
	fmt.Fprintln(e.stdout, s)
	return nil
}

func cmdNode(ctx context.Context, e env, args []string) error {
	c := newCLI("node", e, false)
	port := c.Int("local-port", localapi.DefaultPort, "port of the local API on 127.0.0.1 (0 picks one)")
	if err := c.parse(args); err != nil {
		return err
	}
	dir, err := c.nodeDir()
	if err != nil {
		return err
	}
	return runNode(ctx, dir, *port, !c.set("local-port"), e.stderr, nil)
}

// runNode runs the node in dir until ctx ends: it finds members, serves them
// and serves the local API on 127.0.0.1:localPort. ready, if not nil, is
// called once the local API is listening, with the API's handler (no token
// check) for a caller that serves it itself. A busy localPort fails, unless
// fallback is set (the port was not asked for): then a free port is used.
// Log lines go to logw.
func runNode(ctx context.Context, dir string, localPort int, fallback bool, logw io.Writer, ready func(http.Handler)) error {
	// IMECE_OFFLINE=1 keeps the node on loopback with no DHT, relays or mDNS
	// (for tests: nothing leaves the machine).
	var logMu sync.Mutex
	logf := func(format string, args ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		fmt.Fprintf(logw, "%s %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
	}
	n, err := node.Open(dir, node.Options{Local: os.Getenv("IMECE_OFFLINE") == "1", Log: logf})
	if err != nil {
		return err
	}
	defer n.Close()
	api, err := localapi.Listen(n, dir, localPort)
	if err != nil && fallback && localPort != 0 {
		api, err = localapi.Listen(n, dir, 0)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(logw, "node %q (%s) in network %s; local API on %s\n", n.Name(), n.Key().Short(), n.Network(), api.Addr())
	if ready == nil {
		fmt.Fprintln(logw, "headless: no web page. Use the imece commands (imece --help); for the dashboard run the node from `imece app` instead.")
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	if ready != nil {
		ready(api.API())
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, serve := range []func() error{
		func() error { return n.Serve(ctx) },
		func() error { return api.Serve(ctx) },
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := serve(); err != nil {
				errs <- err
				stop() // one half failing takes the other down
			}
		}()
	}
	<-ctx.Done()
	wg.Wait()
	close(errs)
	var all []error
	for err := range errs {
		all = append(all, err)
	}
	return errors.Join(all...)
}
