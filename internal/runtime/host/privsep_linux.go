//go:build linux

package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/bigbadbyte/runbox/internal/privhelper"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/runtime/host/sandbox"
)

// Serve answers the dropped daemon's requests on c with local (root) until
// the daemon closes its end (rfc GHA-026 §4). Every request is validated
// against pol first; nothing the daemon sends is used as a path.
func Serve(c *privhelper.Conn, pol privhelper.Policy, local *Local) error {
	for {
		b, fd, err := privhelper.RecvRaw(c)
		if errors.Is(err, privhelper.ErrClosed) {
			return nil
		}
		if err != nil {
			return err
		}
		resp := handle(b, fd, pol, local)
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		if err := privhelper.SendRaw(c, resp); err != nil {
			return err
		}
	}
}

// handle decodes, validates and runs one request.
func handle(b []byte, fd int, pol privhelper.Policy, local *Local) privhelper.Response {
	req, err := privhelper.Decode(b)
	if err == nil {
		err = pol.Validate(req)
	}
	if err != nil {
		return privhelper.Response{Err: "refused: " + err.Error()}
	}
	resp, err := run(req, fd, pol, local)
	if err != nil {
		resp.Err = err.Error()
	}
	return resp
}

func run(req privhelper.Request, fd int, _ privhelper.Policy, local *Local) (privhelper.Response, error) {
	var resp privhelper.Response
	switch req.Op {
	case privhelper.OpUnpackImage:
		return resp, unpackFD(local, req.ImageID, fd)
	case privhelper.OpPrepareRoot:
		return resp, prepare(local, req)
	case privhelper.OpStickyReset:
		return resp, local.StickyReset(req.Sticky)
	case privhelper.OpMakeDirs:
		return resp, local.MakeDirs(req.Runner)
	case privhelper.OpCleanupRoot:
		return resp, local.CleanupRoot(req.Runner)
	case privhelper.OpStartUnit:
		return resp, local.StartUnit(UnitRequest{Runner: req.Runner, Unit: req.Unit, Slice: req.Slice, NetPid: req.NetPid,
			Limits: runtime.ResourceLimits{CPUs: req.CPUs, MemoryMB: req.MemoryMB, PidsLimit: req.Pids, CPUShares: req.Shares, MemoryLowMB: req.LowMB}})
	case privhelper.OpStopUnit:
		return resp, local.StopUnit(req.Unit)
	case privhelper.OpUnitActive:
		resp.Active = local.UnitActive(req.Unit)
		return resp, nil
	case privhelper.OpReadFile:
		data, err := local.ReadFile(req.Runner, req.Path)
		resp.Data = data[:min(len(data), 64<<10)]
		return resp, err
	case privhelper.OpNetPid:
		pid, err := local.NetPid(req.Runner)
		resp.Pid = pid
		return resp, err
	}
	return resp, fmt.Errorf("unhandled op %s", req.Op)
}

// unpackFD unpacks the image tar arriving on the passed fd.
func unpackFD(local *Local, id string, fd int) error {
	if fd < 0 {
		return errors.New("unpack: no image stream")
	}
	dup, err := unix.Dup(fd)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(dup), "image")
	defer f.Close()
	return local.UnpackImage(id, f)
}

// prepare decodes the sandbox spec (checked by Local) and prepares the root.
func prepare(local *Local, req privhelper.Request) error {
	var sp sandbox.Spec
	if err := json.Unmarshal(req.Spec, &sp); err != nil {
		return err
	}
	return local.PrepareRoot(Prepare{Runner: req.Runner, ImageID: req.ImageID, Holder: req.Unit,
		ResolvConf: req.ResolvConf, Hostname: req.Runner, Spec: sp, Sticky: req.Sticky})
}

// Client is Root over the privilege helper (the dropped daemon's side).
type Client struct{ C *privhelper.Conn }

// HasImage: rootfs/<id>/.complete exists (the directories are traversable
// for everyone, the marker world-readable).
func (c Client) HasImage(id string) bool {
	_, err := os.Stat(Dir + "/rootfs/" + id + "/.complete")
	return err == nil
}

// UnpackImage streams the tar to the helper over a pipe passed as fd.
func (c Client) UnpackImage(id string, r io.Reader) error {
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(pw, r)
		pw.Close()
		done <- err
	}()
	_, callErr := c.C.Call(privhelper.Request{Op: privhelper.OpUnpackImage, ImageID: id}, int(pr.Fd()))
	pr.Close()
	if err := <-done; err != nil && callErr == nil && !strings.Contains(err.Error(), "broken pipe") {
		return err
	}
	return callErr
}

// PrepareRoot sends the spec; the helper checks it.
func (c Client) PrepareRoot(p Prepare) error {
	b, err := json.Marshal(p.Spec)
	if err != nil {
		return err
	}
	_, err = c.C.Call(privhelper.Request{Op: privhelper.OpPrepareRoot, Runner: p.Runner, ImageID: p.ImageID,
		Unit: p.Holder, ResolvConf: p.ResolvConf, Spec: b, Sticky: p.Sticky}, -1)
	return err
}

// StickyReset asks the helper.
func (c Client) StickyReset(key string) error {
	_, err := c.C.Call(privhelper.Request{Op: privhelper.OpStickyReset, Sticky: key}, -1)
	return err
}

// MakeDirs asks the helper.
func (c Client) MakeDirs(runner string) error {
	_, err := c.C.Call(privhelper.Request{Op: privhelper.OpMakeDirs, Runner: runner}, -1)
	return err
}

// CleanupRoot asks the helper.
func (c Client) CleanupRoot(runner string) error {
	_, err := c.C.Call(privhelper.Request{Op: privhelper.OpCleanupRoot, Runner: runner}, -1)
	return err
}

// StartUnit asks the helper.
func (c Client) StartUnit(u UnitRequest) error {
	l := u.Limits
	_, err := c.C.Call(privhelper.Request{Op: privhelper.OpStartUnit, Runner: u.Runner, Unit: u.Unit, Slice: u.Slice,
		NetPid: u.NetPid, CPUs: l.CPUs, MemoryMB: l.MemoryMB, Pids: l.PidsLimit, Shares: l.CPUShares, LowMB: l.MemoryLowMB}, -1)
	return err
}

// StopUnit asks the helper.
func (c Client) StopUnit(unit string) error {
	_, err := c.C.Call(privhelper.Request{Op: privhelper.OpStopUnit, Unit: unit}, -1)
	return err
}

// UnitActive asks the helper (false on error).
func (c Client) UnitActive(unit string) bool {
	r, err := c.C.Call(privhelper.Request{Op: privhelper.OpUnitActive, Unit: unit}, -1)
	return err == nil && r.Active
}

// ReadFile asks the helper.
func (c Client) ReadFile(runner, path string) ([]byte, error) {
	r, err := c.C.Call(privhelper.Request{Op: privhelper.OpReadFile, Runner: runner, Path: path}, -1)
	return r.Data, err
}

// NetPid asks the helper.
func (c Client) NetPid(runner string) (int, error) {
	r, err := c.C.Call(privhelper.Request{Op: privhelper.OpNetPid, Runner: runner}, -1)
	return r.Pid, err
}

var _ Root = Client{}
