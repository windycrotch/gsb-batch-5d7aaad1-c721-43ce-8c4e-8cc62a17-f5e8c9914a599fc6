package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rfc GHA-028: runner.imageAuth.

const iaBase = "url: https://github.com/x\napp: {clientID: Iv1, installationID: 1, privateKeyFile: KEY}\n"

func TestImageAuthValidation(t *testing.T) {
	pw := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(pw, []byte("tok-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, auth, want string }{
		{"none (anonymous)", "", ""},
		{"inline", "{username: bot, password: tok}", ""},
		{"file", "{username: bot, passwordFile: " + pw + "}", ""},
		{"both secrets", "{username: bot, password: tok, passwordFile: " + pw + "}", "not both"},
		{"user without secret", "{username: bot}", "go together"},
		{"secret without user", "{password: tok}", "go together"},
		{"missing file", "{username: bot, passwordFile: /nonexistent/pw}", "passwordFile"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := iaBase
			if c.auth != "" {
				body += "runner: {imageAuth: " + c.auth + "}\n"
			}
			_, err := resolveFile(t, body, nil, nil)
			if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
}

func TestImageAuthPasswordFileRead(t *testing.T) {
	pw := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(pw, []byte("tok-from-file\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := resolveFile(t, iaBase+"runner: {imageAuth: {username: bot, passwordFile: "+pw+"}}\n", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := profile(t, r, DefaultProfile).Run.ImageAuth.Password; got != "tok-from-file" {
		t.Fatalf("password %q (trailing newline must be trimmed)", got)
	}
}

// Env-only secret: root env, and per aux profile.
func TestImageAuthFromEnv(t *testing.T) {
	c := Default()
	if err := LoadFile(c, write(t, iaBase+"runner: {imageAuth: {username: bot}}\n")); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"GHA_SCALESET_RUNNER_IMAGEAUTH_PASSWORD": "tok-from-env"}
	if err := ApplyEnv(c, func(k string) (string, bool) { v, ok := env[k]; return v, ok }); err != nil {
		t.Fatal(err)
	}
	if err := c.Finalize(); err != nil || c.Run.ImageAuth.Password != "tok-from-env" {
		t.Fatalf("root env: %v %q", err, c.Run.ImageAuth.Password)
	}

	body := iaBase + "aux:\n  priv:\n    url: https://github.com/x\n    name: priv\n    runner: {imageAuth: {username: bot2}}\n"
	r, err := resolveFile(t, body, []string{"GHA_SCALESET_AUX_PRIV_RUNNER_IMAGEAUTH_PASSWORD=tok-aux"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a := profile(t, r, "priv").Run.ImageAuth; a.Username != "bot2" || a.Password != "tok-aux" {
		t.Fatalf("aux env: %+v", a)
	}
}

// A user: child gets the password file through the handoff, never from disk.
func TestImageAuthPasswordFileHandedOff(t *testing.T) {
	old := Handed
	t.Cleanup(func() { Handed = old })
	Handed = map[string][]byte{"/root-only/pw": []byte("tok-handed\n")}
	r, err := resolveFile(t, iaBase+"runner: {imageAuth: {username: bot, passwordFile: /root-only/pw}}\n", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := profile(t, r, DefaultProfile).Run.ImageAuth.Password; got != "tok-handed" {
		t.Fatalf("password %q", got)
	}
}

func TestImageAuthNeverPrinted(t *testing.T) {
	r, err := resolveFile(t, iaBase+"runner: {imageAuth: {username: bot, password: s3cr3t-tok}}\n", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := Dump(r)
	if strings.Contains(d, "s3cr3t") || !strings.Contains(d, "runner.imageAuth.password=***") {
		t.Fatalf("password leaked or not masked:\n%s", d)
	}
}
