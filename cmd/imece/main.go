// Command imece is the imece node: a daemon, and the commands that talk to it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"syscall"
)

// version is reported to MCP clients.
const version = "1.6.0"

// env is what a command runs against, so tests can run commands in process.
type env struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

type command struct {
	summary string
	usage   string // the arguments, for the help text
	run     func(ctx context.Context, e env, args []string) error
}

var commands map[string]command

func init() {
	commands = map[string]command{
		"init":     {"make a new network and its secret, with this node in it", "[--name N] [--port 9715]", cmdInit},
		"join":     {"join a network: reads its secret from stdin", "[--name N] [--port 9715] [--secret-file F]", cmdJoin},
		"secret":   {"show the network secret, make a new one, or switch to one", "[--new | --set [--secret-file F]]", cmdSecret},
		"node":     {"run the node with no web page (headless: a server, a script): find members, serve them, and the local API", "[--local-port 7811]", cmdNode},
		"status":   {"show this node", "", cmdStatus},
		"peers":    {"list known members", "", cmdPeers},
		"post":     {"give out a task", "<title> [--body T | --body-file F] [--tags a,b] [--priority N] [--after id,id] [--scope S] [--size N] [--allow-subtasks] [--file path[:name]]... [--repo DIR [--base REF] [--path P]...]", cmdPost},
		"tasks":    {"list your tasks, or show one", "[id] [--status open,submitted]", cmdTasks},
		"accept":   {"accept a submitted result", "<id>", cmdAccept},
		"reject":   {"reject a submitted result", "<id> --reason TEXT", cmdReject},
		"reopen":   {"reopen a blocked or cancelled task", "<id> [--body TEXT]", cmdReopen},
		"cancel":   {"cancel a task", "<id>", cmdCancel},
		"wait":     {"wait until a result, a question or a release comes for your decision (run it in the background)", "[--since UNIX] [--timeout 1h]", cmdWait},
		"stale":    {"list stale results, or adopt one", "[--adopt ID]", cmdStale},
		"jobs":     {"list the tasks you took", "", cmdJobs},
		"receipts": {"list receipts", "", cmdReceipts},
		"outputs":  {"write a task's result files into a directory", "<id> --to DIR", cmdOutputs},
		"fetch":    {"bring a task's code result into a repository", "<id> --repo DIR", cmdFetch},
		"inputs":   {"download the inputs of a job you took", "<owner> <task>", cmdInputs},
		"submit":   {"hand in the result of a job you took", "<owner> <task> --summary TEXT [--file path[:name]]... [--repo WORKREPO [--base COMMIT]]", cmdSubmit},
		"app":      {"run the web page (setup, dashboard, secret) and the node it starts; opens in the browser; also the service the installer sets up", "[--no-open] [--start] [--attach] [--port 7810] [--local-port 7811]", cmdApp},
		"mcp":      {"run the MCP server on stdio (for an agent)", "", cmdMCP},
		"prompts":  {"list the texts imece gives an agent, or copy built-in ones to ~/.imece/prompts to change them", "[NAME...]", cmdPrompts},
		"agent":    {"add the /imece-todo, /imece-project and /imece-report commands to an agent; --refresh writes them again where they are (for updates)", "<claude|cursor|codex> | --refresh", cmdAgent},
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, env{os.Stdin, os.Stdout, os.Stderr}, os.Args[1:]))
}

// run executes one command line and returns the exit code.
func run(ctx context.Context, e env, args []string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		usage(e.stderr)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	cmd, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(e.stderr, "imece: unknown command %q\n\n", args[0])
		usage(e.stderr)
		return 2
	}
	err := cmd.run(ctx, e, args[1:])
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, new(usageError)):
		fmt.Fprintf(e.stderr, "imece %s: %v\nusage: imece %s %s\n", args[0], err, args[0], cmd.usage)
		return 2
	}
	fmt.Fprintf(e.stderr, "imece %s: %v\n", args[0], err)
	return 1
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: imece <command> [flags]\n\nTwo ways to run a node: `imece node` is headless (no web page; use the commands below),\n`imece app` opens a web page to set up, run and watch the node (the dashboard is there).\n\ncommands:")
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "  %-9s %s\n", n, commands[n].summary)
	}
	fmt.Fprintln(w, "\nEvery command takes --dir (else $IMECE_DIR, else ~/.imece/default).")
	fmt.Fprintln(w, "Commands other than init, join, secret, node and app need a running node (`imece node`, or `imece app` with the node started); they take --json for raw output.")
}
