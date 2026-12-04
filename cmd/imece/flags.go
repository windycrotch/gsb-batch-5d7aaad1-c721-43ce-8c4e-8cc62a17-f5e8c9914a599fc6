package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"imece/internal/identity"
	"imece/internal/localapi"
)

// usageError is a mistake in the command line, answered with the usage.
type usageError struct{ msg string }

func (u usageError) Error() string { return u.msg }

func usagef(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

// cli holds the flags every command shares and the positional arguments.
type cli struct {
	*flag.FlagSet
	dir  string
	json bool
	args []string
}

// newCLI makes a flag set with --dir and, when asJSON, --json.
func newCLI(name string, e env, asJSON bool) *cli {
	c := &cli{FlagSet: flag.NewFlagSet(name, flag.ContinueOnError)}
	c.SetOutput(e.stderr)
	c.StringVar(&c.dir, "dir", "", "node directory (default $IMECE_DIR, else ~/.imece/default)")
	if asJSON {
		c.BoolVar(&c.json, "json", false, "print raw JSON")
	}
	return c
}

// set says whether the flag was given on the command line.
func (c *cli) set(name string) bool {
	given := false
	c.Visit(func(f *flag.Flag) { given = given || f.Name == name })
	return given
}

// parse reads flags and positional arguments in any order. A node key is
// base64url and can start with "-" (about one key in 64): an argument that is
// no flag of the command but is a key is positional, not an unknown flag.
// "--" ends the flags, and a flag's value may start with "-".
func (c *cli) parse(args []string) error {
	var flags []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			c.args = append(c.args, args[i+1:]...)
			break
		}
		if len(a) < 2 || a[0] != '-' {
			c.args = append(c.args, a)
			continue
		}
		name, _, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		f := c.Lookup(name)
		if f == nil && isKey(a) {
			c.args = append(c.args, a)
			continue
		}
		flags = append(flags, a)
		if f != nil && !hasValue && !isBoolFlag(f) && i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	return c.FlagSet.Parse(flags)
}

// isKey tells whether s is a node's public key.
func isKey(s string) bool {
	_, err := identity.PublicKey(s).Bytes()
	return err == nil
}

func isBoolFlag(f *flag.Flag) bool {
	b, ok := f.Value.(interface{ IsBoolFlag() bool })
	return ok && b.IsBoolFlag()
}

// positional checks the number of positional arguments.
func (c *cli) positional(min, max int) error {
	if len(c.args) < min || len(c.args) > max {
		return usagef("expected %d to %d argument(s), got %d", min, max, len(c.args))
	}
	return nil
}

// nodeDir resolves the node directory.
func (c *cli) nodeDir() (string, error) {
	if c.dir != "" {
		return c.dir, nil
	}
	if d := os.Getenv("IMECE_DIR"); d != "" {
		return d, nil
	}
	return defaultNodeDir()
}

// textsDir is the folder of the user's own copies of the texts imece gives
// an agent: $IMECE_PROMPTS, else ~/.imece/prompts. It is one folder for the
// user, not one for each node: the commands imece agent writes are for the
// user too, and every node must see them with the same texts.
func textsDir() string {
	if d := os.Getenv("IMECE_PROMPTS"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".imece", "prompts")
}

// defaultNodeDir is ~/.imece/default.
func defaultNodeDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("no home directory: %w (use --dir)", err)
	}
	return filepath.Join(home, ".imece", "default"), nil
}

func (c *cli) client() (*localapi.Client, error) {
	dir, err := c.nodeDir()
	if err != nil {
		return nil, err
	}
	return localapi.NewClient(filepath.Join(dir, localapi.FileName))
}
