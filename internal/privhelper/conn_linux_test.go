//go:build linux

package privhelper

import (
	"io"
	"os"
	"strings"
	"testing"
)

// Round trip over a real socket pair, with an fd passed alongside.
func TestCallOverSocketPair(t *testing.T) {
	p, c, err := Pair()
	if err != nil {
		t.Fatal(err)
	}
	server, client := NewConn(p), NewConn(c)
	defer server.Close()
	go func() {
		for {
			b, fd, err := RecvRaw(server)
			if err != nil {
				return
			}
			req, _ := Decode(b)
			resp := Response{Active: req.Op == OpUnitActive}
			if fd >= 0 {
				f := os.NewFile(uintptr(fd), "x")
				data, _ := io.ReadAll(f)
				f.Close()
				resp.Data = data
			}
			if req.Op == OpStopUnit {
				resp.Err = "refused: nope"
			}
			_ = SendRaw(server, resp)
		}
	}()
	r, err := client.Call(Request{Op: OpUnitActive, Unit: "u"}, -1)
	if err != nil || !r.Active {
		t.Fatal(r, err)
	}
	if _, err := client.Call(Request{Op: OpStopUnit}, -1); err == nil || !strings.Contains(err.Error(), "refused: nope") {
		t.Fatalf("error not returned: %v", err)
	}
	pr, pw, _ := os.Pipe()
	_, _ = pw.WriteString("tar bytes")
	pw.Close()
	r, err = client.Call(Request{Op: OpUnpackImage}, int(pr.Fd()))
	pr.Close()
	if err != nil || string(r.Data) != "tar bytes" {
		t.Fatalf("fd not passed: %q %v", r.Data, err)
	}
	client.Close()
	if _, _, err := RecvRaw(server); err != ErrClosed {
		t.Fatalf("closed peer: %v", err)
	}
}
