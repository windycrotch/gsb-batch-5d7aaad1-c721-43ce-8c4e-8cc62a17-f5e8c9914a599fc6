package scaler

import (
	"bufio"
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bigbadbyte/runbox/internal/ci"
)

// Early per-job volume attach (rfc GHA-038). The job-started hook reports the
// job's identity ("job_claim <unix> <owner/repo> <run id>" in the phases file)
// before the CI system's own start message arrives (GitHub: up to one ~50 s
// long-poll later). The claim is a pointer, not a source: it is accepted only
// when a job this pool was given and that has not started yet has the same
// owner/repo and run id, and the attach uses THAT job's identity. The repo
// volume is attached at once; the workflow volume too when every waiting job
// of that run in this pool has the same workflow (a claim names the run, not
// the job). The start message still confirms both; a contradiction kills the
// runner.

// offerTTL: an accepted offer no runner claimed or started within this is
// dropped (the job went elsewhere or was cancelled).
const offerTTL = 30 * time.Minute

// claimDeadline: an early attach the start message has not confirmed within
// this kills the runner (never run long on an unconfirmed identity).
const claimDeadline = 2 * time.Minute

// jobClaim is a job identity reported from inside a runner.
type jobClaim struct {
	At                       time.Time
	Owner, Repository, RunID string
}

var claimRE = regexp.MustCompile(`^job_claim ([0-9]+(?:\.[0-9]+)?) ([A-Za-z0-9][A-Za-z0-9._-]*)/([A-Za-z0-9._-]+) ([0-9]+)$`)

// parseClaim returns the first well-formed claim in a phases file.
func parseClaim(s string) (jobClaim, bool) {
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		m := claimRE.FindStringSubmatch(strings.TrimSpace(sc.Text()))
		if m == nil || m[3] == "." || m[3] == ".." || strings.HasPrefix(m[2], ".") {
			continue
		}
		sec, err := strconv.ParseFloat(m[1], 64)
		if err != nil || sec <= 0 {
			continue
		}
		return jobClaim{At: time.Unix(0, int64(sec*1e9)), Owner: m[2], Repository: m[3], RunID: m[4]}, true
	}
	return jobClaim{}, false
}

// offerBook keeps the offers this pool accepted until a runner claims or
// starts them. A run with several jobs offers each one: one claim each.
type offerBook struct {
	mu     sync.Mutex
	offers []bookedOffer
}

type bookedOffer struct {
	job ci.Job
	at  time.Time
}

func repoKey(owner, repo string) string { return strings.ToLower(owner + "/" + repo) }

func (b *offerBook) add(now time.Time, os ...ci.Offer) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, o := range os {
		if o.Job.RunID != "" && o.Job.Owner != "" && o.Job.Repository != "" {
			b.offers = append(b.offers, bookedOffer{job: o.Job, at: now})
		}
	}
}

// take matches a claim against an open offer and removes it. oneWorkflow:
// every open offer of that run (the taken one included) names the same,
// usable workflow, so the claiming runner's workflow is known too (a claim
// names the run, not the job).
func (b *offerBook) take(now time.Time, c jobClaim) (j ci.Job, oneWorkflow, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expireLocked(now)
	want := repoKey(c.Owner, c.Repository)
	at := -1
	oneWorkflow = true
	for i, o := range b.offers {
		if o.job.RunID != c.RunID || repoKey(o.job.Owner, o.job.Repository) != want {
			continue
		}
		if at < 0 {
			at, j = i, o.job
		} else if workflowOf(o.job) != workflowOf(j) {
			oneWorkflow = false
		}
	}
	if at < 0 {
		return ci.Job{}, false, false
	}
	b.offers = append(b.offers[:at], b.offers[at+1:]...)
	return j, oneWorkflow && workflowOf(j) != "", true
}

// workflowOf: the job's workflow file key, "" when it has none usable.
func workflowOf(j ci.Job) string {
	k, err := jobKey("workflow", j)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.Join(k, "/"))
}

// started drops the offer a started job came from (it is no longer open).
func (b *offerBook) started(j ci.Job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	want := repoKey(j.Owner, j.Repository)
	for i, o := range b.offers {
		if o.job.RunID == j.RunID && repoKey(o.job.Owner, o.job.Repository) == want && (j.ID == "" || o.job.ID == "" || o.job.ID == j.ID) {
			b.offers = append(b.offers[:i], b.offers[i+1:]...)
			return
		}
	}
}

func (b *offerBook) expireLocked(now time.Time) {
	kept := b.offers[:0]
	for _, o := range b.offers {
		if now.Sub(o.at) < offerTTL {
			kept = append(kept, o)
		}
	}
	b.offers = kept
}

func (b *offerBook) len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.offers)
}

// sameRepo: the start message names the repository the early attach used.
func sameRepo(attached, started ci.Job) bool {
	return repoKey(attached.Owner, attached.Repository) == repoKey(started.Owner, started.Repository)
}

// jobState is per-job bookkeeping beside the Scaler's runners map.
type jobState struct {
	// results: runners already gone whose disk waits for their job's
	// result (rfc GHA-032 refresh), by name.
	results    map[string]chan string
	earlyState // rfc GHA-038: accepted offers + repo volumes attached on a claim
}

// earlyState (rfc GHA-038): the offers this scaler accepted and the runners
// whose repo volume was attached on a claim, waiting for the start message.
type earlyState struct {
	book offerBook
	// cmu serialises a claim check with the start message's confirmation,
	// and nothing else: not opMu, which event handling holds while it starts
	// runners (~0.8 s each), so a burst of starts would delay every claim.
	cmu   sync.Mutex
	emu   sync.Mutex
	early map[string]earlyAttach // by runner name
}

type earlyAttach struct {
	job      ci.Job    // the offer's identity used for the attach
	at       time.Time // when it was attached (deadline)
	workflow bool      // the workflow volume was attached too
}

// earlyRepo: early attach applies (it needs a repo volume).
func (s *Scaler) earlyRepo() bool { return s.hasVolume("repo") }

func (s *Scaler) hasVolume(kind string) bool {
	for _, v := range s.o.JobVolumes {
		if v.Kind == kind {
			return true
		}
	}
	return false
}

// checkClaims reads the claim of each started, idle runner (no start message
// yet, no early attach yet) and attaches its repo volume when the claim
// matches an accepted offer. Runs off the event loop.
func (s *Scaler) checkClaims(ctx context.Context) {
	if !s.earlyRepo() || s.book.len() == 0 {
		return
	}
	for _, r := range s.claimCandidates() {
		s.checkClaim(ctx, r)
	}
}

// claimCandidates: runners up, idle, without a start message or a claim seen.
func (s *Scaler) claimCandidates() []*runner {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cand []*runner
	for _, r := range s.runners {
		if !r.busy && !r.retiring && !r.pending && r.phases.JobStarted.IsZero() && !s.isEarly(r.name) {
			cand = append(cand, r)
		}
	}
	return cand
}

// checkClaim reads one runner's claim and attaches its repo volume when the
// claim matches an accepted offer (the offer's identity is used).
func (s *Scaler) checkClaim(ctx context.Context, r *runner) {
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	b, err := s.readPhases(rctx, r.h)
	cancel()
	if err != nil {
		return
	}
	c, ok := parseClaim(string(b))
	if !ok {
		return
	}
	j, oneWorkflow, ok := s.book.take(s.o.Now(), c)
	if !ok {
		s.log.Warn("job claim matches no accepted job: waiting for the start message", "runner", r.name,
			"repo", c.Owner+"/"+c.Repository, "run", c.RunID)
		s.o.Metrics.EarlyAttach("no_offer")
		s.markEarly(r.name, earlyAttach{}) // seen: not read again
		return
	}
	kinds := s.earlyKinds(oneWorkflow)
	s.markEarly(r.name, earlyAttach{job: j, at: s.o.Now(), workflow: slices.Contains(kinds, "workflow")})
	s.attachKinds(ctx, ci.RunnerJob{Runner: r.name, Job: j}, kinds...)
	for _, k := range kinds {
		s.o.Metrics.VolumeAttachTime(k, "claimed", s.o.Now().Sub(c.At))
	}
	s.o.Metrics.EarlyAttach("attached")
	s.log.Info("volumes attached on the job's claim", "runner", r.name, "kinds", strings.Join(kinds, ","),
		"repo", j.Owner+"/"+j.Repository, "run", j.RunID)
}

// earlyKinds: the volume kinds a matched claim attaches: repo always; the
// workflow volume when the claim's run has one workflow in this pool.
func (s *Scaler) earlyKinds(oneWorkflow bool) []string {
	kinds := []string{"repo"}
	if oneWorkflow && s.hasVolume("workflow") {
		kinds = append(kinds, "workflow")
	}
	return kinds
}

func (s *Scaler) isEarly(name string) bool {
	s.emu.Lock()
	defer s.emu.Unlock()
	_, ok := s.early[name]
	return ok
}

func (s *Scaler) markEarly(name string, a earlyAttach) {
	s.emu.Lock()
	defer s.emu.Unlock()
	if s.early == nil {
		s.early = map[string]earlyAttach{}
	}
	s.early[name] = a
}

// takeEarly returns and forgets a runner's early attach.
func (s *Scaler) takeEarly(name string) (earlyAttach, bool) {
	s.emu.Lock()
	defer s.emu.Unlock()
	a, ok := s.early[name]
	delete(s.early, name)
	return a, ok && !a.at.IsZero()
}

// confirmEarly runs on the start message: the kinds already attached on the
// claim (the rest still to attach), or ok=false when the runner was killed
// (the start message names another repo, or another workflow than the one
// attached).
func (s *Scaler) confirmEarly(ctx context.Context, rj ci.RunnerJob) (done []string, ok bool) {
	s.book.started(rj.Job)
	a, early := s.takeEarly(rj.Runner)
	if !early {
		return nil, true
	}
	done = []string{"repo"}
	match := sameRepo(a.job, rj.Job)
	if a.workflow {
		done = append(done, "workflow")
		match = match && workflowOf(a.job) == workflowOf(rj.Job)
	}
	if match {
		s.o.Metrics.EarlyAttach("confirmed")
		return done, true
	}
	s.log.Error("start message contradicts the job's claim: killing the runner", "runner", rj.Runner,
		"claimed", a.job.Owner+"/"+a.job.Repository+" "+a.job.WorkflowRef,
		"started", rj.Job.Owner+"/"+rj.Job.Repository+" "+rj.Job.WorkflowRef)
	s.o.Metrics.EarlyAttach("mismatch")
	s.retire(ctx, rj.Runner, "job claim contradicted by the start message")
	return nil, false
}

// expireEarly kills runners whose early attach the start message has not
// confirmed within claimDeadline.
func (s *Scaler) expireEarly(ctx context.Context) {
	now := s.o.Now()
	s.emu.Lock()
	var dead []string
	for name, a := range s.early {
		if !a.at.IsZero() && now.Sub(a.at) > claimDeadline {
			dead = append(dead, name)
			delete(s.early, name)
		}
	}
	s.emu.Unlock()
	for _, name := range dead {
		s.log.Error("no start message within the claim deadline: killing the runner", "runner", name, "deadline", claimDeadline)
		s.o.Metrics.EarlyAttach("expired")
		s.retire(ctx, name, "job claim not confirmed in time")
	}
}

// forgetEarly drops state of a runner that is gone.
func (s *Scaler) forgetEarly(name string) {
	s.emu.Lock()
	defer s.emu.Unlock()
	delete(s.early, name)
}

// ClaimInterval: how often runners are checked for a job claim while an
// accepted job waits for its start message (rfc GHA-038).
const ClaimInterval = 500 * time.Millisecond

// WatchClaims checks for job claims every ClaimInterval until ctx ends. Cheap
// when nothing waits: it returns at once without an accepted offer or a repo
// volume. Serialised with the start message's confirmation (cmu), not with
// all of event handling: an attach on a claim never races the confirmation,
// and runner starts don't delay it.
func (s *Scaler) WatchClaims(ctx context.Context) {
	if !s.earlyRepo() {
		return
	}
	t := time.NewTicker(ClaimInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s.book.len() == 0 {
				continue
			}
			s.cmu.Lock()
			s.checkClaims(ctx)
			s.cmu.Unlock()
		}
	}
}
