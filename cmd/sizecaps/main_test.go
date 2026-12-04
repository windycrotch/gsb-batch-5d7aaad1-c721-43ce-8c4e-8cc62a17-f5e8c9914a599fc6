package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, name, src string) string {
	t.Helper()
	d := t.TempDir()
	p := filepath.Join(d, name)
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return d
}

func find(fs []Finding, check, name string) *Finding {
	for i := range fs {
		if fs[i].Check == check && fs[i].Name == name {
			return &fs[i]
		}
	}
	return nil
}

func TestChecks(t *testing.T) {
	body := strings.Repeat("\tx++\n", 61)
	src := "package p\n\n" +
		"func long() {\n\tx := 0\n" + body + "\t_ = x\n}\n\n" +
		"func params(a, b, c, d, e, f int) {}\n\n" +
		"func cx(a, b bool) {\n" + strings.Repeat("\tif a && b {\n\t}\n", 6) + "}\n\n" +
		"func deep(a bool) {\n\tif a {\n\t\tfor {\n\t\t\tswitch {\n\t\t\tdefault:\n\t\t\t\tif a {\n\t\t\t\t\tfor range 3 {\n\t\t\t\t\t}\n\t\t\t\t}\n\t\t\t}\n\t\t}\n\t}\n}\n\n" +
		"func elseif(a int) {\n\tif a == 1 {\n\t} else if a == 2 {\n\t} else if a == 3 {\n\t} else if a == 4 {\n\t} else if a == 5 {\n\t}\n}\n\n" +
		"type S struct {\n" + strings.Repeat("\tA, B int\n", 8) + "}\n\n" +
		"type I interface {\n\tA()\n\tB()\n\tC()\n\tD()\n\tE()\n\tF()\n\tG()\n}\n\n" +
		"type T struct{}\n\nfunc (t *T) m(a, b, c, d, e, f int) {}\n"
	d := write(t, "p.go", src)
	fs, err := scanDir(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		check, name string
		want        int
	}{
		{"func-lines", "long", 63},
		{"params", "params", 6},
		{"complexity", "cx", 13},
		{"nesting", "deep", 5},
		{"fields", "S", 16},
		{"methods", "I", 7},
		{"params", "T.m", 6},
	} {
		f := find(fs, c.check, c.name)
		if f == nil || f.Value != c.want {
			t.Errorf("%s %s: got %+v want %d", c.check, c.name, f, c.want)
		}
	}
	if f := find(fs, "nesting", "elseif"); f != nil {
		t.Errorf("else-if chains must not add depth: %+v", f)
	}
	if f := find(fs, "complexity", "elseif"); f != nil {
		t.Errorf("elseif complexity 6 under cap: %+v", f)
	}
}

func TestSkipsTestsAndExceptions(t *testing.T) {
	d := write(t, "p_test.go", "package p\n\nfunc params(a, b, c, d, e, f int) {}\n")
	if fs, _ := scanDir(d); len(fs) != 0 {
		t.Fatalf("test files must be skipped: %+v", fs)
	}
	d = write(t, "p.go", "package p\n\nfunc params(a, b, c, d, e, f int) {}\n")
	fs, _ := scanDir(d)
	exc := filepath.Join(t.TempDir(), "exc")
	key := "params " + filepath.ToSlash(filepath.Join(d, "p.go")) + ":params"
	_ = os.WriteFile(exc, []byte("# comment\n"+key+" generated signature\n"), 0o644)
	out, _ := os.CreateTemp(t.TempDir(), "out")
	if ok, err := evaluate(fs, exc, false, out); err != nil || !ok {
		t.Fatalf("excepted finding must pass: ok=%v err=%v", ok, err)
	}
	_ = os.WriteFile(exc, []byte(key+" x\nparams other.go:f stale one\n"), 0o644)
	if ok, _ := evaluate(fs, exc, false, out); ok {
		t.Fatal("a stale exception must fail")
	}
	_ = os.WriteFile(exc, []byte("params p.go:params\n"), 0o644)
	if _, err := evaluate(fs, exc, false, out); err == nil {
		t.Fatal("an exception without a reason must be rejected")
	}
	if ok, _ := evaluate(fs, "", false, out); ok {
		t.Fatal("a finding without an exception must fail")
	}
}

// The binary as CI runs it: exit 0 clean, 1 on findings, 2 on bad input.
func TestMainExitCodes(t *testing.T) {
	if os.Getenv("SIZECAPS_MAIN") == "1" {
		os.Args = append([]string{"sizecaps"}, strings.Fields(os.Getenv("SIZECAPS_ARGS"))...)
		main()
		return
	}
	clean := write(t, "ok.go", "package p\n\nfunc f() {}\n")
	bad := write(t, "bad.go", "package p\n\nfunc f(a, b, c, d, e, f int) {}\n\ntype G[T any] struct{}\n\nfunc (g *G[T]) m() {}\n")
	broken := write(t, "x.go", "package p\nfunc {\n")
	for args, want := range map[string]int{
		clean:                               0,
		bad:                                 1,
		broken:                              2,
		"-exceptions /nonexistent " + clean: 2,
		"-report " + bad:                    1,
	} {
		cmd := exec.Command(os.Args[0], "-test.run=TestMainExitCodes")
		cmd.Env = append(os.Environ(), "SIZECAPS_MAIN=1", "SIZECAPS_ARGS="+args)
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		if code != want {
			t.Errorf("sizecaps %s: exit %d, want %d", args, code, want)
		}
	}
}

func TestEdgeShapes(t *testing.T) {
	src := "package p\n\n" +
		"type E struct {\n\tio.Reader\n\tA int\n}\n\n" + // embedded field counts 1
		"type I interface {\n\tio.Reader\n\tM()\n}\n\n" + // embedded interface not a method
		"func decl()\n\n" + // no body (assembly)
		"func sel(c chan int) {\n\tselect {\n\tcase <-c:\n\tdefault:\n\t}\n\tif x := 1; x > 0 {\n\t} else {\n\t}\n}\n" +
		"type T struct{}\n\nfunc (T) v() {}\n"
	d := write(t, "e.go", src)
	fs, err := scanDir(d)
	if err != nil || len(fs) != 0 {
		t.Fatalf("all under caps: %+v %v", fs, err)
	}
	if countFields(nil) != 0 {
		t.Fatal("nil field list")
	}
}
