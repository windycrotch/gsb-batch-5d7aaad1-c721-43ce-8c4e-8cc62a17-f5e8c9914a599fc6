package main

import (
	"context"
	"time"

	"github.com/bigbadbyte/runbox/internal/ci"
	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/runtime"
)

// A changed runner.image (or its credentials) is pulled and contract-checked
// before new runners use it (rfc GHA-029 §4): runner starts never pull, so
// without it a new image would only fail at start. For the host runtime the
// preflight also unpacks the image (gigabytes, minutes), so it runs in the
// background (rfc RBX-002): the reload returns at once, the profile keeps
// its previous image until the new one passed, and a newer image cancels
// a pending preflight.

// imagePreflightTimeout bounds one background preflight.
var imagePreflightTimeout = 15 * time.Minute

func imageChanged(old, p config.Profile) bool {
	return old.Config == nil || old.Run.Image != p.Run.Image || old.Run.ImageAuth != p.Run.ImageAuth
}

// withImageOf: p with old's runner image and credentials.
func withImageOf(p, old config.Profile) config.Profile {
	if old.Config == nil {
		return p
	}
	c := *p.Config
	c.Run.Image, c.Run.ImageAuth = old.Run.Image, old.Run.ImageAuth
	p.Config = &c
	return p
}

func (s *supervisor) preflightInBackground(pr *profileRun, p config.Profile) {
	ctx, cancel := context.WithTimeout(s.ctx, imagePreflightTimeout)
	pr.pMu.Lock()
	if pr.imagePending != nil {
		pr.imagePending() // superseded by this one
	}
	pr.imagePending = cancel
	pr.imageGen++
	gen := pr.imageGen
	pr.pMu.Unlock()
	s.d.log.Info("config reload: new runner image, preflight running; runners keep the previous image until it passes",
		"profile", p.ID, "image", p.Run.Image)
	go func() {
		defer cancel()
		err := s.preflightImage(ctx, pr, p)
		if ctx.Err() == context.Canceled {
			return // superseded or shutting down
		}
		if err != nil {
			pr.clearPending(gen)
			s.d.log.Error("config reload: new runner image not usable; this profile keeps its previous runner settings",
				"profile", p.ID, "image", p.Run.Image, "err", err)
			return
		}
		if !pr.applyImage(p, gen) {
			return // a newer reload replaced it meanwhile
		}
		s.d.log.Info("config reload: new runner image ready", "profile", p.ID, "image", p.Run.Image)
		if sc := pr.scaler(); sc != nil {
			s.applyLive(pr, sc, pr.profile())
		}
	}()
}

func (s *supervisor) preflightImage(ctx context.Context, pr *profileRun, p config.Profile) error {
	drv, err := ci.Get(p.Driver)
	if err != nil {
		return err
	}
	auth := runtime.ImageAuth{Username: p.Run.ImageAuth.Username, Password: p.Run.ImageAuth.Password}
	return pr.rt.Preflight(ctx, runtime.PreflightSpec{Network: p.Run.Network, Image: p.Run.Image, Contract: drv.Image().Contract, Auth: auth})
}

func (pr *profileRun) profile() config.Profile {
	pr.pMu.Lock()
	defer pr.pMu.Unlock()
	return pr.p
}

func (pr *profileRun) setProfile(p config.Profile) {
	pr.pMu.Lock()
	pr.p = p
	pr.pMu.Unlock()
}

// swapProfile sets p and returns the previous one.
func (pr *profileRun) swapProfile(p config.Profile) config.Profile {
	pr.pMu.Lock()
	defer pr.pMu.Unlock()
	old := pr.p
	pr.p = p
	return old
}

// applyImage: p's image becomes the profile's, if the preflight that
// checked it (gen) is still the pending one; the rest of the profile stays
// as the latest reload set it.
func (pr *profileRun) applyImage(p config.Profile, gen uint64) bool {
	pr.pMu.Lock()
	defer pr.pMu.Unlock()
	if pr.imagePending == nil || pr.imageGen != gen {
		return false
	}
	cur := pr.p
	if cur.Config == nil {
		return false
	}
	c := *cur.Config
	c.Run.Image, c.Run.ImageAuth = p.Run.Image, p.Run.ImageAuth
	cur.Config = &c
	pr.p = cur
	pr.imagePending = nil
	return true
}

// clearPending: preflight gen ended without applying (failed).
func (pr *profileRun) clearPending(gen uint64) {
	pr.pMu.Lock()
	if pr.imageGen == gen {
		pr.imagePending = nil
	}
	pr.pMu.Unlock()
}
