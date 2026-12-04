//go:build !linux

package runtime

// Non-Linux builds (macOS): the host-side mount features are unavailable.
// Config resolution rejects every setting that would need them (see
// config.PlatformSupport), so these are only reached if that check is bypassed.

// HostMounter is unavailable outside Linux.
type HostMounter struct{}

// EnsureShared is unavailable outside Linux.
func (HostMounter) EnsureShared(string) error { return ErrUnsupported }

// AttachIDMapped is unavailable outside Linux.
func (HostMounter) AttachIDMapped(string, string, int, bool, bool) error { return ErrUnsupported }

// Detach is unavailable outside Linux.
func (HostMounter) Detach(string) error { return ErrUnsupported }

// Stage is unavailable outside Linux.
func (HostStager) Stage(string, string, Flags) (string, error) { return "", ErrUnsupported }

// Unstage implements Unstager (nothing was staged off Linux).
func (HostStager) Unstage(string) error { return nil }
