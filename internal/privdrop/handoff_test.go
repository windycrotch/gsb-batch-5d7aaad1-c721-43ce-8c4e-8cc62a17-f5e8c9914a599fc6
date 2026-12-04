package privdrop

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestItoa(t *testing.T) {
	for _, i := range []int{0, 1, 9, 10, 42, 100, 12345} {
		if got := itoa(i); got != strconv.Itoa(i) {
			t.Fatalf("itoa(%d) = %q", i, got)
		}
	}
}

func TestHandoffEnvIndexesByPosition(t *testing.T) {
	d := t.TempDir()
	var paths []string
	for i := 0; i < 12; i++ {
		p := d + "/f" + strconv.Itoa(i)
		if err := os.WriteFile(p, []byte{byte(i), 0, '|', '='}, 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	paths[3] = "" // skipped, index 3 must not appear
	env, err := HandoffEnv(paths)
	if err != nil || len(env) != 11 {
		t.Fatalf("env=%d err=%v", len(env), err)
	}
	if !strings.HasPrefix(env[10], envFilePrefix+"11="+paths[11]+"|") {
		t.Fatalf("last entry %q", env[10])
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, envFilePrefix+"3=") {
			t.Fatal("empty path got an entry")
		}
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	got := TakeHandoff()
	if len(got) != 11 {
		t.Fatalf("took %d files", len(got))
	}
	for i, p := range paths {
		if p == "" {
			continue
		}
		if b := got[p]; len(b) != 4 || b[0] != byte(i) || b[1] != 0 || b[2] != '|' {
			t.Fatalf("%s: %q", p, b)
		}
	}
}

func TestHandoffEnvNone(t *testing.T) {
	env, err := HandoffEnv(nil)
	if err != nil || env != nil {
		t.Fatalf("env=%v err=%v", env, err)
	}
}

func TestTakeHandoffMalformedIsUnsetAndIgnored(t *testing.T) {
	t.Setenv(envFilePrefix+"0", "no-separator")
	t.Setenv(envFilePrefix+"1", "/p|***not base64***")
	t.Setenv(envFilePrefix+"2", "/a|b|"+"aGk=") // last "|" splits
	t.Setenv("GHA_SCALESET_OTHER", "untouched")
	got := TakeHandoff()
	if len(got) != 1 || string(got["/a|b"]) != "hi" {
		t.Fatalf("got %q", got)
	}
	for _, k := range []string{"0", "1", "2"} {
		if _, set := os.LookupEnv(envFilePrefix + k); set {
			t.Fatalf("%s%s not unset", envFilePrefix, k)
		}
	}
	if os.Getenv("GHA_SCALESET_OTHER") != "untouched" {
		t.Fatal("unrelated variable removed")
	}
}
