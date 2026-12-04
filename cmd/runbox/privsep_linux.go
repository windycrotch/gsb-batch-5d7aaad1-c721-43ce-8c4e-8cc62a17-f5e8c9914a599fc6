package main

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/privhelper"
	"github.com/bigbadbyte/runbox/internal/runtime"
	hostrt "github.com/bigbadbyte/runbox/internal/runtime/host"
)

// Privilege separation for the host runtime (rfc GHA-026 §4): the root
// parent serves (hostHelper), the dropped child connects (useHelper).

// helperFD is the child's end of the socket pair (ExecServe's ExtraFiles[0]).
const helperFD = 3

// hostHelper returns the root parent's serve loop, with a policy built from
// the config the parent itself read (nothing the child says widens it).
func hostHelper(res *config.Resolved) func(*os.File) error {
	pol, local := helperPolicy(res)
	return func(f *os.File) error { return hostrt.Serve(privhelper.NewConn(f), pol, local) }
}

// helperPolicy: the slices the root phase created, and the host paths a
// runner may bind (the profiles' volumes and job-volume slot trees).
func helperPolicy(res *config.Resolved) (privhelper.Policy, *hostrt.Local) {
	slices := map[string]bool{"": true}
	var allowed []string
	for id, sl := range profileSlices(res) {
		_ = id
		slices[sl] = true
	}
	for _, p := range res.Profiles {
		for _, v := range p.Volumes {
			if v.HostPath != "" {
				allowed = append(allowed, filepath.Clean(v.HostPath), filepath.Join(stageDir(), p.ID+"-"))
			}
		}
		for _, jv := range jobVolumes(p.Config) {
			allowed = append(allowed, filepath.Join(jv.Base, ".slots")+"/")
		}
	}
	self, _ := os.Executable()
	userns := len(res.Profiles) > 0 && res.Profiles[0].Run.Sandbox.Host.Userns // root only, from the parent's own config
	local := &hostrt.Local{Sys: hostrt.HostSys{}, Self: self, Userns: userns, Allowed: func(path string) bool {
		path = filepath.Clean(path)
		for _, a := range allowed {
			if path == strings.TrimSuffix(a, "/") || strings.HasPrefix(path, strings.TrimSuffix(a, "/")+"/") || (strings.HasSuffix(a, "-") && strings.HasPrefix(path, a)) {
				return true
			}
		}
		return false
	}}
	return privhelper.Policy{Dir: hostrt.Dir, Slices: slices}, local
}

// useHelper: in the dropped child, the host backend's root operations go
// to the parent over fd 3 (when the parent serves one).
func useHelper() {
	var st unix.Stat_t
	if unix.Fstat(helperFD, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return // no helper: the parent didn't pass one
	}
	unix.CloseOnExec(helperFD) // never inherited by anything the daemon runs
	f := privhelper.NewFile(helperFD, "privhelper")
	if b, err := runtime.Get(hostrt.Name); err == nil {
		if hb, ok := b.(*hostrt.Backend); ok {
			hb.UseRoot(hostrt.Client{C: privhelper.NewConn(f)})
		}
	}
}
