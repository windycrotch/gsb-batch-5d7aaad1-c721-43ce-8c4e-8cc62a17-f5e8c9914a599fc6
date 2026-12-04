package main

import (
	"context"
	"errors"
	"net/netip"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// multi is the shared view of several backends (rfc GHA-017: profiles on
// different runtimes) for the daemon-wide services, which only know a
// runner's backend id: Pid and Addr ask each backend that can answer, in
// order, until one does. Everything else is the first backend's (the
// services only use Name, Capabilities, Pid and Addr).
type multi struct {
	runtime.Backend
	all []runtime.Backend
}

// multiBackend returns the shared view of bs (len >= 2).
func multiBackend(bs []runtime.Backend) runtime.Backend { return multi{Backend: bs[0], all: bs} }

// Pid implements runtime.PidSource over every backend that has one.
func (m multi) Pid(ctx context.Context, h runtime.Handle) (int, error) {
	err := errors.New("no runtime has host pids")
	for _, b := range m.all {
		if ps, ok := b.(runtime.PidSource); ok {
			var p int
			if p, err = ps.Pid(ctx, runtime.Handle{Backend: b.Name(), ID: h.ID}); err == nil {
				return p, nil
			}
		}
	}
	return 0, err
}

// Addr implements runtime.Addresser over every backend that has one.
func (m multi) Addr(ctx context.Context, h runtime.Handle, network string) (netip.Addr, error) {
	err := errors.New("no runtime has container addresses")
	for _, b := range m.all {
		if a, ok := b.(runtime.Addresser); ok {
			var ip netip.Addr
			if ip, err = a.Addr(ctx, runtime.Handle{Backend: b.Name(), ID: h.ID}, network); err == nil {
				return ip, nil
			}
		}
	}
	return netip.Addr{}, err
}

var (
	_ runtime.PidSource = multi{}
	_ runtime.Addresser = multi{}
)
