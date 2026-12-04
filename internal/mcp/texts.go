package mcp

import (
	"embed"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// The texts imece gives an agent (the server's instructions, the prompts and
// the commands imece agent writes, the prompt of the app's agent) are
// Markdown files in prompts/, built into the binary. A file of the same name in Texts.Dir replaces one,
// so a user can change what imece tells an agent without a new build.
//
// A file can hold another with {{> name}} (name without .md); the shared
// steps and rules are such files, so that two prompts cannot drift apart.
// Other {{NAME}} marks are filled in by the code that renders the text.

//go:embed prompts/*.md
var builtin embed.FS

// Texts reads the texts; the zero value gives the built-in ones.
type Texts struct {
	// Dir holds the files that replace the built-in ones; "" for none.
	Dir string
}

// include is a {{> name}} mark.
var include = regexp.MustCompile(`\{\{>\s*([A-Za-z0-9._-]+)\s*\}\}`)

// TextNames lists the built-in texts, without .md.
func TextNames() []string {
	ents, _ := fs.ReadDir(builtin, "prompts")
	var names []string
	for _, e := range ents {
		names = append(names, strings.TrimSuffix(e.Name(), ".md"))
	}
	sort.Strings(names)
	return names
}

// Builtin is the built-in text of name, as it is in its file; ok is false if
// there is no such text.
func Builtin(name string) (string, bool) {
	b, err := builtin.ReadFile("prompts/" + name + ".md")
	return string(b), err == nil
}

// Overridden tells if Dir has a file that replaces the text of name.
func (t Texts) Overridden(name string) bool {
	if t.Dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(t.Dir, name+".md"))
	return err == nil
}

// raw is the text of one file: the user's file if Dir has one that can be
// read, else the built-in one. Line ends become \n, and the line end at the
// end of the file is removed: a file ends with one, the text does not.
func (t Texts) raw(name string) string {
	var b []byte
	var err error
	if t.Dir != "" {
		b, err = os.ReadFile(filepath.Join(t.Dir, name+".md"))
	}
	if t.Dir == "" || err != nil {
		b, _ = builtin.ReadFile("prompts/" + name + ".md")
	}
	s := strings.ReplaceAll(string(b), "\r\n", "\n")
	return strings.TrimSuffix(s, "\n")
}

// text is the text of name with the files it includes put in; a mark of a
// file that is not there stays as it is.
func (t Texts) text(name string) string { return t.expand(t.raw(name), 0) }

func (t Texts) expand(s string, depth int) string {
	if depth > 8 { // a file that includes itself
		return s
	}
	return include.ReplaceAllStringFunc(s, func(m string) string {
		name := include.FindStringSubmatch(m)[1]
		if _, ok := Builtin(name); !ok && !t.Overridden(name) {
			return m
		}
		return t.expand(t.raw(name), depth+1)
	})
}
