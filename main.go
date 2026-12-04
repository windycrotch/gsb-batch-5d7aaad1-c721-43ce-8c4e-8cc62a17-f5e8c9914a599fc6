package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"
)

var (
	version   = "0.3"
	buildDate = "unknown"
)

func main() {
	defer crashLog()

	listen := flag.String("l", "", "listen addr")
	nolog := flag.Int("nolog", 0, "write log file")
	noprint := flag.Int("noprint", 0, "print stdout")
	loglevel := flag.String("loglevel", "info", "log level")
	user := flag.String("u", "", "username")
	password := flag.String("p", "", "password")
	drain := flag.String("drain", "10s", "drain window for in-flight connections on shutdown (e.g. 5s, 1m); 0 closes them immediately")
	showVersion := flag.Bool("v", false, "show version")

	flag.Parse()

	if *showVersion {
		fmt.Printf("socksserver %s (built %s)\n", version, buildDate)
		return
	}

	if *listen == "" {
		flag.Usage()
		return
	}

	drainTimeout, err := time.ParseDuration(*drain)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid -drain value %q: %v\n", *drain, err)
		return
	}

	level := levelInfo
	if nameToLevel(*loglevel) >= 0 {
		level = nameToLevel(*loglevel)
	}
	initLogger(level, "socksserver", *nolog > 0, *noprint > 0)
	logInfo("socksserver %s starting...", version)

	srv, err := NewServer(*listen, *user, *password, drainTimeout)
	if err != nil {
		logError("Error listening for tcp packets: %s", err)
		return
	}
	logInfo("listen ok %s", srv.Addr())
	if drainTimeout > 0 {
		logInfo("drain policy: on shutdown, stop accepting and wait up to %s for in-flight connections, then force close the rest; a second signal forces immediate close", drainTimeout)
	} else {
		logInfo("drain policy: on shutdown, stop accepting and force close in-flight connections immediately; a second signal forces immediate close")
	}

	// Graceful shutdown on SIGINT / SIGTERM. A second signal while draining
	// forces an immediate close of all in-flight connections.
	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-sigChan
		logInfo("received signal %s, initiating graceful shutdown...", sig)
		go func() {
			sig2 := <-sigChan
			logInfo("received signal %s during shutdown, forcing immediate close of all connections", sig2)
			srv.ForceClose()
		}()
		srv.Shutdown()
	}()

	srv.Serve()
	// Wait for the drain/force-close to finish so no connection goroutines
	// or resources are left behind when the process exits.
	srv.Wait()
	logInfo("socksserver stopped")
}
