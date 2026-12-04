package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"imece/internal/mcp"
)

// cmdPrompts lists the texts imece gives an agent, and copies the built-in
// ones the user names into the texts folder, where the user can change them.
func cmdPrompts(_ context.Context, e env, args []string) error {
	c := newCLI("prompts", e, false)
	if err := c.parse(args); err != nil {
		return err
	}
	dir := textsDir()
	if dir == "" {
		return errors.New("no home directory: set IMECE_PROMPTS")
	}
	texts := mcp.Texts{Dir: dir}
	if len(c.args) == 0 {
		fmt.Fprintf(e.stdout, "A file NAME.md in %s replaces the built-in text NAME.\n\n", dir)
		for _, name := range mcp.TextNames() {
			mark := "built-in"
			if texts.Overridden(name) {
				mark = "yours: " + filepath.Join(dir, name+".md")
			}
			fmt.Fprintf(e.stdout, "  %-16s %s\n", name, mark)
		}
		fmt.Fprintf(e.stdout, "\nimece prompts NAME... copies the built-in texts there, to change them.\n"+
			"After a change, run imece agent again for the commands it wrote; the MCP server reads the files on each call.\n")
		return nil
	}
	for _, name := range c.args {
		if _, ok := mcp.Builtin(name); !ok {
			return usagef("no text %q: imece prompts lists them", name)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, name := range c.args {
		text, _ := mcp.Builtin(name)
		path := filepath.Join(dir, name+".md")
		if _, err := os.Stat(path); err == nil {
			fmt.Fprintf(e.stdout, "kept %s (it is there already)\n", path)
			continue
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(e.stdout, "wrote %s\n", path)
	}
	return nil
}
