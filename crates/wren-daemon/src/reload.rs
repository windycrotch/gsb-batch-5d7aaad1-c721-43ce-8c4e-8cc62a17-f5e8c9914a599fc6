//! # Full-configuration hot-reload (SIGHUP)
//!
//! Wren re-reads its configuration file on `SIGHUP` and applies the delta to the
//! running daemon *without* a restart. The router already reconciles static routes
//! and route filters live, and the BGP engine reconciles its neighbour set live
//! (see `router::reload_statics`, `router::FilterReload` and `bgp::BgpReconfig`).
//! This module generalises the same idea to the dynamic protocol engines
//! (OSPF/OSPFv3, RIP/RIPng, Babel, IS-IS) and VRRP, which cannot be reconfigured
//! mid-session as cheaply: for those a change is applied by cleanly **stopping and
//! restarting just that engine's task**, leaving every other engine untouched.
//!
//! ## What reconciles live vs restarts-per-engine
//!
//! | Config area              | On SIGHUP                                         |
//! |--------------------------|--------------------------------------------------|
//! | `[[static]]`             | live delta into the RIB/FIB (no engine involved) |
//! | `[[filter]]`/`[import]`  | live filter-set swap in the router               |
//! | BGP `[[neighbor]]`       | live add/remove of neighbours (session preserved)|
//! | OSPF/OSPFv3/RIP/RIPng/…  | **task restart** of that one engine              |
//! | VRRP `[[vrrp]]`          | **task restart** of the VRRP engine              |
//!
//! A restarted engine drops and re-forms its adjacencies (its routes are re-learned
//! as it reconverges); no other engine, session or the daemon process is disturbed.
//!
//! ## Ordered generation handoff
//!
//! Every supervised engine is managed as a sequence of *generations*. A reload
//! applies to one engine at a time and [`Supervisor::apply`] only returns once the
//! engine's handoff has a definite, observable result:
//!
//! * **stop / restart** — the old generation receives its stop signal and its task
//!   is awaited to completion (its channels and shutdown subscriptions are released
//!   when its task ends) *before* a new generation is spawned. Two generations of
//!   the same engine therefore never run concurrently, and a restart can never leave
//!   an old generation's subscriptions behind. An engine that ignores its stop
//!   signal is aborted after the stop timeout, so a hung generation cannot block a
//!   reload forever and still cannot overlap its replacement.
//! * **start** — a generation is spawned only when none is running; if its
//!   configuration fails to resolve the spawn closure returns `None`, the slot stays
//!   stopped and holds no generation resources, and a later SIGHUP retries.
//!
//! Because `apply` runs to completion inside the daemon's single reload event,
//! consecutive SIGHUPs are naturally serialised: no second reload can start while a
//! generation handoff is in flight.
//!
//! On daemon shutdown the global shutdown signal is relayed into every running
//! generation (including ones spawned on a SIGHUP), and [`Supervisor::join_all`]
//! awaits them within the graceful-shutdown window, aborting any that do not finish
//! in time; the slot's `Drop` is a final backstop that aborts anything still present,
//! so no task handle or subscription can ever outlive the supervisor.
//!
//! ## Limits of a restarted engine (deferred)
//!
//! An engine the [`Supervisor`] (re)starts on SIGHUP runs with a fresh set of
//! internal channels, so two things a startup-spawned engine has are *not* rewired:
//! its `show <proto>` control-socket route (queries reach only the generation that
//! was spawned at startup) and its `redistribute` registration (a hot-started engine
//! advertises no redistributed routes until the next full restart). BFD for a
//! hot-started protocol likewise assumes BFD was enabled at startup. These are
//! documented deferrals, not silent failures — each is logged when it applies.

use std::any::Any;
use std::time::Duration;

use tokio::sync::watch;
use tokio::task::JoinHandle;
use tracing::{info, warn};

/// Upper bound a reload waits for a stopped generation to observe its stop signal and
/// finish on its own before its task is aborted. Real engines exit promptly (their
/// `select!` loops are stop-aware); the timeout only protects a reload from a wedged
/// generation and is injected (shortened) by tests.
const DEFAULT_STOP_TIMEOUT: Duration = Duration::from_secs(5);

/// One managed engine's *reload signature*: the parts of its configuration a SIGHUP
/// compares to decide whether the engine must be (re)started. Restricted to what the
/// hot-reload actually acts on — whether the protocol is enabled, and its interface
/// set — so an unrelated edit elsewhere in the file does not needlessly bounce an
/// adjacency. `ifaces` is normalised (sorted, deduplicated) so it compares
/// order-independently.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Sig {
    /// Whether the protocol is enabled in this configuration.
    pub enabled: bool,
    /// The engine's interface set (for VRRP, `"iface/vrid"` keys), normalised.
    pub ifaces: Vec<String>,
}

impl Sig {
    /// Build a signature from an enabled flag and an interface-name iterator,
    /// normalising the set so it compares order-independently.
    pub fn new<I, S>(enabled: bool, ifaces: I) -> Self
    where
        I: IntoIterator<Item = S>,
        S: Into<String>,
    {
        let mut v: Vec<String> = ifaces.into_iter().map(Into::into).collect();
        v.sort();
        v.dedup();
        Sig { enabled, ifaces: v }
    }
}

/// The action a SIGHUP implies for one managed engine, from its previously-running
/// signature (`None` = not running) and the freshly-read one.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Action {
    /// No change — leave the engine exactly as it is.
    None,
    /// The protocol became enabled — start it.
    Start,
    /// The protocol became disabled — stop it.
    Stop,
    /// The protocol stayed enabled but its interface set changed — restart it.
    Restart,
}

/// Decide what a SIGHUP must do to one engine: compare the running signature (if any)
/// against the newly-read one. A disabled engine is represented by `running = None`.
pub fn plan_action(running: Option<&Sig>, new: &Sig) -> Action {
    match (running.is_some(), new.enabled) {
        (false, false) => Action::None,
        (false, true) => Action::Start,
        (true, false) => Action::Stop,
        (true, true) => {
            if running == Some(new) {
                Action::None
            } else {
                Action::Restart
            }
        }
    }
}

/// The add/remove/change breakdown of a keyed configuration diff, used for the
/// human-readable reload log lines (and unit-tested against the router's own static
/// and filter reconcilers).
#[derive(Debug, Default, PartialEq, Eq)]
pub struct Delta {
    /// Keys present only in the new configuration.
    pub added: Vec<String>,
    /// Keys present only in the old configuration.
    pub removed: Vec<String>,
    /// Keys in both whose value changed.
    pub changed: Vec<String>,
}

impl Delta {
    /// Whether nothing changed at all (all three lists empty).
    pub fn is_empty(&self) -> bool {
        self.added.is_empty() && self.removed.is_empty() && self.changed.is_empty()
    }
}

/// Diff two keyed sets into an add/remove/change [`Delta`]. The keys are rendered
/// with `Display` (sorted, so the result is deterministic); values are compared with
/// `PartialEq` to detect an in-place change. This is the shape both the static-route
/// reload (keyed by prefix) and the filter reload (keyed by protocol) take.
pub fn diff_keyed<K, V>(
    old: &std::collections::BTreeMap<K, V>,
    new: &std::collections::BTreeMap<K, V>,
) -> Delta
where
    K: Ord + std::fmt::Display,
    V: PartialEq,
{
    let mut d = Delta::default();
    for (k, v) in new {
        match old.get(k) {
            None => d.added.push(k.to_string()),
            Some(old_v) if old_v != v => d.changed.push(k.to_string()),
            Some(_) => {}
        }
    }
    for k in old.keys() {
        if !new.contains_key(k) {
            d.removed.push(k.to_string());
        }
    }
    d.added.sort();
    d.removed.sort();
    d.changed.sort();
    d
}

/// A sender end of a restarted engine's channel, parked so the channel stays open for
/// the engine's lifetime (a closed control/redist channel would otherwise leave a
/// `select!` arm permanently disabled). Boxed as `Any` because engines differ in their
/// channel value types; the box is only ever held, never downcast.
pub type Parked = Box<dyn Any + Send>;

/// What a respawn closure returns after spawning a fresh engine generation: its task
/// handle and the parked sender ends that keep its fresh channels open.
pub struct SpawnOut {
    /// The spawned engine task.
    pub join: JoinHandle<()>,
    /// Sender ends kept alive for the generation's lifetime.
    pub parked: Vec<Parked>,
}

/// Builds and spawns one fresh generation of an engine from a freshly-read config and
/// a per-engine stop signal. Returns `None` when the protocol is disabled in that
/// config or its configuration failed to resolve (already logged). Defined per
/// protocol in `main` so it can capture that engine's clonable wiring
/// (`updates_tx`, the BFD register/notify senders, the backend, …).
pub type Respawn =
    Box<dyn FnMut(&wren_config::Config, watch::Receiver<bool>) -> Option<SpawnOut> + Send>;

/// Computes an engine's reload signature from a configuration. Defined per protocol in
/// `main` alongside its [`Respawn`].
pub type SigOf = Box<dyn Fn(&wren_config::Config) -> Sig + Send>;

/// The definite result of applying one SIGHUP to a single managed engine, returned by
/// [`Supervisor::apply`] so callers (and tests with an injected engine double) can
/// observe the actual generation lifecycle rather than infer it from the plan.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum EngineResult {
    /// Configuration unchanged — the running generation (if any) was left untouched.
    Unchanged,
    /// No generation was running and none was required (the protocol stays disabled).
    RemainedStopped,
    /// A new generation was spawned where none was running.
    Started,
    /// The running generation ended and was replaced by a freshly spawned one.
    Restarted,
    /// The running generation ended and no replacement was spawned.
    Stopped,
    /// A start/restart was required but the respawn closure could not build the engine
    /// (unparseable configuration): the slot is stopped and holds no resources.
    StartFailed,
}

/// One engine's outcome within an [`Supervisor::apply`] run.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Outcome {
    /// The supervised engine's registered name.
    pub name: &'static str,
    /// What actually happened to it.
    pub result: EngineResult,
}

/// One supervised engine's live state within the [`Supervisor`].
struct Slot {
    /// Human name for logs (`"ospf"`, `"vrrp"`, …).
    name: &'static str,
    /// The signature of the running generation, or `None` when the engine is stopped.
    running: Option<Sig>,
    /// Stop signal for the running generation (flip to `true` to end it).
    stop: Option<watch::Sender<bool>>,
    /// Owned cancellation handle; replacing/stopping the generation must not
    /// leave its daemon-wide shutdown subscription behind.
    relay: Option<JoinHandle<()>>,
    /// Task handle of the running generation. Startup-spawned generations hand their
    /// handle to the supervisor via [`Supervisor::attach_handle`]; reload-spawned ones
    /// are stored here directly. Owned here so a stop/restart can await the old
    /// generation's exit before spawning its successor, and shutdown can await every
    /// generation — however it was started — inside the grace window.
    join: Option<JoinHandle<()>>,
    /// Parked sender ends keeping the running generation's fresh channels open.
    parked: Vec<Parked>,
    /// How to read this engine's signature from a config.
    sig_of: SigOf,
    /// How to (re)spawn this engine from a config.
    respawn: Respawn,
}

impl Drop for Slot {
    /// Best-effort last-resort cleanup. The normal paths ([`stop_generation`] on a
    /// reload, [`Supervisor::join_all`] on shutdown) already await every generation;
    /// this only guarantees an early-return or forgotten slot never leaves a task
    /// handle or shutdown subscription behind.
    fn drop(&mut self) {
        detach_generation(self);
    }
}

/// Supervises the dynamic protocol engines across configuration hot-reloads. Holds a
/// per-engine stop signal and a respawn closure; on [`apply`](Supervisor::apply) it
/// diffs each engine's signature and starts / stops / restarts only the ones that
/// changed, leaving the rest — and every BGP session and static route — untouched.
pub struct Supervisor {
    slots: Vec<Slot>,
    /// The daemon-wide shutdown signal. Each spawned generation gets a per-engine stop
    /// that a small relay flips when this fires, so an engine still emits its protocol
    /// goodbye on Ctrl-C exactly as a startup-spawned one does.
    global: watch::Sender<bool>,
    /// How long a stop/restart waits for the old generation to exit before aborting it.
    stop_timeout: Duration,
}

impl Supervisor {
    /// Create an empty supervisor tied to the daemon-wide shutdown signal.
    pub fn new(global: watch::Sender<bool>) -> Self {
        Supervisor {
            slots: Vec::new(),
            global,
            stop_timeout: DEFAULT_STOP_TIMEOUT,
        }
    }

    /// Same as [`new`](Supervisor::new) but with an explicit per-generation stop
    /// timeout — used by tests that need handoffs to resolve quickly.
    #[cfg(test)]
    pub fn with_stop_timeout(global: watch::Sender<bool>, stop_timeout: Duration) -> Self {
        Supervisor {
            slots: Vec::new(),
            global,
            stop_timeout,
        }
    }

    fn slot_mut(&mut self, name: &str) -> Option<&mut Slot> {
        self.slots.iter_mut().find(|s| s.name == name)
    }

    /// Register a managed engine's reload behaviour. Called once per protocol at
    /// startup (before the reload loop), whether or not the protocol is enabled, so a
    /// protocol that is off at startup can still be started by a later SIGHUP. If the
    /// engine was already spawned at startup, attach the closures to that live slot via
    /// [`mark_started`](Supervisor::mark_started) first; otherwise this creates a
    /// stopped slot.
    pub fn register(&mut self, name: &'static str, sig_of: SigOf, respawn: Respawn) {
        if let Some(slot) = self.slot_mut(name) {
            slot.sig_of = sig_of;
            slot.respawn = respawn;
        } else {
            self.slots.push(Slot {
                name,
                running: None,
                stop: None,
                relay: None,
                join: None,
                parked: Vec::new(),
                sig_of,
                respawn,
            });
        }
    }

    /// Record that a startup-spawned engine is running under `sig`, returning the stop
    /// receiver `main` must hand that engine in place of a direct `shutdown` subscribe.
    /// The returned receiver flips when either the daemon shuts down (relayed here) or a
    /// SIGHUP stops/restarts this engine. The startup task's `JoinHandle` must be given
    /// to the supervisor with [`attach_handle`](Supervisor::attach_handle) so its exit
    /// can be awaited as part of an ordered handoff and of graceful shutdown.
    pub fn mark_started(&mut self, name: &'static str, sig: Sig) -> watch::Receiver<bool> {
        let (stop_tx, stop_rx) = watch::channel(false);
        let relay = spawn_shutdown_relay(&self.global, stop_tx.clone());
        if let Some(slot) = self.slot_mut(name) {
            detach_generation(slot);
            slot.running = Some(sig);
            slot.stop = Some(stop_tx);
            slot.relay = Some(relay);
        } else {
            // Registered later; park the state in a placeholder slot.
            self.slots.push(Slot {
                name,
                running: Some(sig),
                stop: Some(stop_tx),
                relay: Some(relay),
                join: None,
                parked: Vec::new(),
                sig_of: Box::new(|_| Sig::new(false, Vec::<String>::new())),
                respawn: Box::new(|_, _| None),
            });
        }
        stop_rx
    }

    /// Hand over the `JoinHandle` of the startup-spawned generation that previously
    /// called [`mark_started`](Supervisor::mark_started). From here on the supervisor
    /// owns the task: it is awaited (or aborted after the stop timeout) on a reload
    /// handoff and awaited again within the graceful-shutdown window, so a
    /// startup-spawned engine has exactly the same lifecycle guarantees as one spawned
    /// by a SIGHUP.
    pub fn attach_handle(&mut self, name: &str, join: JoinHandle<()>) {
        let slot = self
            .slot_mut(name)
            .unwrap_or_else(|| panic!("attach_handle for unregistered engine {name:?}"));
        slot.join = Some(join);
    }

    /// Apply a freshly-read configuration to every managed engine, one engine at a
    /// time. A stopped or restarted engine's old generation is fully torn down — stop
    /// signal sent and its task awaited, so its channels and shutdown subscriptions are
    /// released — before any replacement is spawned; generations of one engine can
    /// therefore never overlap, even across consecutive SIGHUPs (each `apply` completes
    /// before the reload event can run again). Returns the per-engine outcome so the
    /// caller can log/report what actually happened; an engine whose configuration could
    /// not be resolved is reported as [`EngineResult::StartFailed`], never as running.
    pub async fn apply(&mut self, cfg: &wren_config::Config) -> Vec<Outcome> {
        // `global` is cloned out so each slot can be borrowed mutably in the loop while
        // the relay helper still reads the daemon shutdown signal.
        let global = self.global.clone();
        let stop_timeout = self.stop_timeout;
        let mut outcomes = Vec::with_capacity(self.slots.len());
        for slot in &mut self.slots {
            let new_sig = (slot.sig_of)(cfg);
            let result = match plan_action(slot.running.as_ref(), &new_sig) {
                Action::None => {
                    if slot.running.is_some() {
                        EngineResult::Unchanged
                    } else {
                        EngineResult::RemainedStopped
                    }
                }
                Action::Stop => {
                    stop_generation(slot, stop_timeout).await;
                    info!(protocol = slot.name, "stopped (removed from configuration)");
                    EngineResult::Stopped
                }
                Action::Start => {
                    if spawn_generation(&global, slot, cfg) {
                        slot.running = Some(new_sig);
                        info!(protocol = slot.name, "started (task spawn)");
                        EngineResult::Started
                    } else {
                        warn!(
                            protocol = slot.name,
                            "start failed; engine remains stopped and holds no resources"
                        );
                        EngineResult::StartFailed
                    }
                }
                Action::Restart => {
                    // Ordered handoff: the old generation must be completely gone (task
                    // finished or aborted, channels and subscriptions released) before
                    // the successor is spawned.
                    stop_generation(slot, stop_timeout).await;
                    if spawn_generation(&global, slot, cfg) {
                        slot.running = Some(new_sig);
                        info!(protocol = slot.name, "reloaded (task restart)");
                        EngineResult::Restarted
                    } else {
                        warn!(
                            protocol = slot.name,
                            "old generation stopped but replacement failed to start; \
                             engine remains stopped and holds no resources"
                        );
                        EngineResult::StartFailed
                    }
                }
            };
            outcomes.push(Outcome {
                name: slot.name,
                result,
            });
        }
        outcomes
    }

    /// Await every running generation's task within the graceful-shutdown deadline (the
    /// daemon-wide shutdown signal has already been flipped and relayed into each
    /// per-engine stop, so every generation — whether spawned at startup or on a later
    /// SIGHUP — has been asked to stop). Handles that do not finish in time are aborted;
    /// when this returns, no slot holds a task handle, stop sender, parked channel or
    /// shutdown relay subscription.
    pub async fn join_all(&mut self, deadline: tokio::time::Instant) {
        for slot in &mut self.slots {
            if let Some(stop) = slot.stop.take() {
                let _ = stop.send(true);
            }
            if let Some(relay) = slot.relay.take() {
                relay.abort();
                let _ = relay.await;
            }
            if let Some(join) = slot.join.as_mut() {
                if tokio::time::timeout_at(deadline, join).await.is_err() {
                    // The deadline passed and the engine is still running: abort it and
                    // await the termination rather than detach it, so no task (or the
                    // channels/subscriptions it owns) outlives the supervisor.
                    warn!(
                        protocol = slot.name,
                        "graceful-shutdown window elapsed; aborting engine task"
                    );
                    let mut handle = slot.join.take().expect("handle present above");
                    handle.abort();
                    let _ = (&mut handle).await;
                } else {
                    slot.join = None;
                }
            }
            slot.parked.clear();
            slot.running = None;
        }
    }
}

/// Signal a slot's running generation and wait for its task to actually finish, so the
/// generation has released every channel and shutdown subscription before control
/// returns. A task that does not observe its stop within `timeout` is aborted. Leaves
/// the slot with no generation of any kind.
async fn stop_generation(slot: &mut Slot, timeout: Duration) {
    if let Some(stop) = slot.stop.take() {
        let _ = stop.send(true);
    }
    if let Some(relay) = slot.relay.take() {
        // The relay's only job was to forward shutdown into this generation's stop;
        // tear it down deterministically so its global subscription is released here
        // rather than whenever the runtime happens to drop the finished task.
        relay.abort();
        let _ = relay.await;
    }
    if let Some(join) = slot.join.as_mut() {
        match tokio::time::timeout(timeout, &mut *join).await {
            Ok(Ok(())) => slot.join = None,
            Ok(Err(e)) => {
                warn!(protocol = slot.name, error = %e, "engine task panicked");
                slot.join = None;
            }
            Err(_) => {
                // The engine ignored its stop signal long enough to endanger the
                // handoff: abort it, then await its actual termination so every
                // resource it owns (channels, subscriptions, in-task guards) is
                // released before a successor generation can start. An aborted task
                // resolves at its next await point, so this completes promptly.
                warn!(
                    protocol = slot.name,
                    "engine did not stop in time; aborting its task"
                );
                let mut handle = slot.join.take().expect("handle present above");
                handle.abort();
                let _ = (&mut handle).await;
            }
        }
    }
    slot.parked.clear();
    slot.running = None;
}

/// Signal and tear down a generation without waiting: used by [`Slot::drop`] and when
/// [`Supervisor::mark_started`] replaces a placeholder. Aborts the relay and any
/// running task so nothing is ever detached.
fn detach_generation(slot: &mut Slot) {
    if let Some(stop) = slot.stop.take() {
        let _ = stop.send(true);
    }
    if let Some(relay) = slot.relay.take() {
        relay.abort();
    }
    if let Some(join) = slot.join.take() {
        join.abort();
    }
    slot.parked.clear();
    slot.running = None;
}

/// Spawn a fresh generation for a slot: mint a per-engine stop, relay the daemon
/// shutdown into it, and call the slot's respawn closure. Returns whether a generation
/// actually started (the closure returns `None` when the protocol is disabled or its
/// config failed to resolve — already logged). On failure the freshly-minted stop
/// sender is dropped without anything subscribing to it, so a failed start leaves no
/// task, relay or subscription behind.
fn spawn_generation(
    global: &watch::Sender<bool>,
    slot: &mut Slot,
    cfg: &wren_config::Config,
) -> bool {
    let (stop_tx, stop_rx) = watch::channel(false);
    match (slot.respawn)(cfg, stop_rx) {
        Some(out) => {
            slot.relay = Some(spawn_shutdown_relay(global, stop_tx.clone()));
            slot.stop = Some(stop_tx);
            slot.join = Some(out.join);
            slot.parked = out.parked;
            true
        }
        None => false,
    }
}

/// Spawn a tiny task that flips `engine_stop` to `true` when the daemon-wide shutdown
/// signal fires, so an engine watching a per-engine stop still emits its protocol
/// goodbye on Ctrl-C. The slot aborts this task on replacement/stop/drop; an
/// engine that exits by itself also releases the subscription immediately.
fn spawn_shutdown_relay(
    global: &watch::Sender<bool>,
    engine_stop: watch::Sender<bool>,
) -> JoinHandle<()> {
    let mut g = global.subscribe();
    tokio::spawn(async move {
        loop {
            // Shutdown may have happened before this task was first polled.
            if *g.borrow() {
                let _ = engine_stop.send(true);
                break;
            }
            tokio::select! {
                _ = engine_stop.closed() => break,
                changed = g.changed() => {
                    if changed.is_err() {
                        let _ = engine_stop.send(true);
                        break;
                    }
                }
            }
        }
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::BTreeMap;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::{Arc, Mutex};
    use std::time::Duration;

    async fn subscriptions(global: &watch::Sender<bool>, expected: usize) {
        tokio::time::timeout(Duration::from_secs(1), async {
            while global.receiver_count() != expected {
                tokio::task::yield_now().await;
            }
        })
        .await
        .expect("shutdown relay subscription leaked");
    }

    /// Observability harness for an injected engine double: records how many
    /// generations were ever spawned, how many are live at once, and every spawned
    /// task's [`AbortHandle`] so a test can prove a wedged generation is aborted
    /// rather than detached. Each generation optionally delays its exit after
    /// observing stop, or ignores the stop entirely.
    #[derive(Clone)]
    struct Harness {
        spawned: Arc<AtomicUsize>,
        live: Arc<AtomicUsize>,
        peak_live: Arc<AtomicUsize>,
        abort_handles: Arc<Mutex<Vec<tokio::task::AbortHandle>>>,
        stop_delay: Duration,
        ignore_stop: bool,
    }

    impl Harness {
        fn new(stop_delay: Duration, ignore_stop: bool) -> Self {
            Harness {
                spawned: Arc::new(AtomicUsize::new(0)),
                live: Arc::new(AtomicUsize::new(0)),
                peak_live: Arc::new(AtomicUsize::new(0)),
                abort_handles: Arc::new(Mutex::new(Vec::new())),
                stop_delay,
                ignore_stop,
            }
        }

        fn spawned(&self) -> usize {
            self.spawned.load(Ordering::SeqCst)
        }

        fn live(&self) -> usize {
            self.live.load(Ordering::SeqCst)
        }

        fn peak_live(&self) -> usize {
            self.peak_live.load(Ordering::SeqCst)
        }

        /// Every spawned generation's abort handle, in spawn order.
        fn abort_handles(&self) -> Vec<tokio::task::AbortHandle> {
            self.abort_handles.lock().unwrap().drain(..).collect()
        }

        fn respawn(self) -> Respawn {
            Box::new(move |_cfg, mut stop| {
                self.spawned.fetch_add(1, Ordering::SeqCst);
                let live = self.live.fetch_add(1, Ordering::SeqCst) + 1;
                self.peak_live.fetch_max(live, Ordering::SeqCst);
                let live_counter = self.live.clone();
                let delay = self.stop_delay;
                let ignore = self.ignore_stop;
                let join = tokio::spawn(async move {
                    let _guard = LiveGuard(live_counter.clone());
                    loop {
                        if *stop.borrow_and_update() {
                            if ignore {
                                // Never exit on stop: only an abort ends this task.
                                std::future::pending::<()>().await;
                            }
                            tokio::time::sleep(delay).await;
                            break;
                        }
                        if stop.changed().await.is_err() {
                            break;
                        }
                    }
                });
                // Keep an observer's copy of the abort handle (AbortHandle is clonable
                // and refers to the same task) so the test can prove a wedged
                // generation is aborted while the supervisor owns the JoinHandle.
                self.abort_handles.lock().unwrap().push(join.abort_handle());
                Some(SpawnOut {
                    join,
                    parked: vec![],
                })
            })
        }
    }

    /// Decrements the shared live-generation count when a generation task ends for
    /// any reason (normal return or abort).
    struct LiveGuard(Arc<AtomicUsize>);

    impl Drop for LiveGuard {
        fn drop(&mut self) {
            self.0.fetch_sub(1, Ordering::SeqCst);
        }
    }

    fn enabled_cfg(rid: &str) -> wren_config::Config {
        wren_config::Config {
            router_id: Some(rid.to_string()),
            ..Default::default()
        }
    }

    fn disabled_cfg() -> wren_config::Config {
        wren_config::Config::default()
    }

    fn register_harness(supervisor: &mut Supervisor, h: Harness) {
        supervisor.register(
            "test-engine",
            Box::new(|cfg| Sig::new(cfg.router_id.is_some(), cfg.router_id.iter().cloned())),
            h.respawn(),
        );
    }

    #[tokio::test]
    async fn repeated_generations_release_their_shutdown_relays() {
        let (global, _) = watch::channel(false);
        let mut supervisor = Supervisor::new(global.clone());
        register_harness(
            &mut supervisor,
            Harness::new(Duration::from_millis(5), false),
        );
        for cycle in 0..100 {
            let mut cfg = enabled_cfg(&format!("192.0.2.{}", cycle + 1));
            supervisor.apply(&cfg).await;
            subscriptions(&global, 1).await;
            cfg.router_id = Some(format!("198.51.100.{}", cycle + 1));
            supervisor.apply(&cfg).await;
            subscriptions(&global, 1).await;
            supervisor.apply(&disabled_cfg()).await;
            subscriptions(&global, 0).await;
        }
        supervisor.apply(&enabled_cfg("192.0.2.1")).await;
        let mut engine = supervisor.slots[0].stop.as_ref().unwrap().subscribe();
        global.send(true).unwrap();
        tokio::time::timeout(Duration::from_secs(1), engine.wait_for(|stop| *stop))
            .await
            .unwrap()
            .unwrap();
        supervisor
            .join_all(tokio::time::Instant::now() + Duration::from_secs(1))
            .await;
        subscriptions(&global, 0).await;
    }

    #[tokio::test]
    async fn restart_waits_for_old_generation_before_spawning_replacement() {
        let (global, _) = watch::channel(false);
        // A generation takes 80 ms to wind down after its stop signal.
        let h = Harness::new(Duration::from_millis(80), false);
        let mut supervisor = Supervisor::new(global.clone());
        register_harness(&mut supervisor, h.clone());

        supervisor.apply(&enabled_cfg("192.0.2.1")).await;
        assert_eq!(h.spawned(), 1);
        assert_eq!(h.live(), 1);

        let start = tokio::time::Instant::now();
        let outcomes = supervisor.apply(&enabled_cfg("192.0.2.2")).await;
        let elapsed = start.elapsed();

        // The handoff blocked until the old generation actually exited.
        assert!(elapsed >= Duration::from_millis(70));
        assert_eq!(h.spawned(), 2);
        assert_eq!(h.live(), 1);
        assert_eq!(h.peak_live(), 1, "two generations must never overlap");
        assert_eq!(outcomes.len(), 1);
        assert_eq!(outcomes[0].result, EngineResult::Restarted);
        subscriptions(&global, 1).await;
    }

    #[tokio::test]
    async fn rapid_reloads_never_overlap_generations_or_leak_subscriptions() {
        let (global, _) = watch::channel(false);
        let h = Harness::new(Duration::from_millis(10), false);
        let mut supervisor = Supervisor::new(global.clone());
        register_harness(&mut supervisor, h.clone());

        // Fifty back-to-back SIGHUPs, each a different interface set (hence a
        // restart), applied serially as the daemon's reload event does.
        for n in 0..50 {
            let outcomes = supervisor
                .apply(&enabled_cfg(&format!("192.0.2.{}", n)))
                .await;
            assert_eq!(h.peak_live(), 1);
            assert_eq!(h.live(), 1);
            if n == 0 {
                assert_eq!(outcomes[0].result, EngineResult::Started);
            } else {
                assert_eq!(outcomes[0].result, EngineResult::Restarted);
            }
            subscriptions(&global, 1).await;
        }
        assert_eq!(h.spawned(), 50);

        supervisor.apply(&disabled_cfg()).await;
        assert_eq!(h.live(), 0);
        subscriptions(&global, 0).await;
    }

    #[tokio::test]
    async fn wedged_generation_is_aborted_and_never_overlaps_its_replacement() {
        let (global, _) = watch::channel(false);
        let h = Harness::new(Duration::from_millis(10), true);
        let mut supervisor =
            Supervisor::with_stop_timeout(global.clone(), Duration::from_millis(50));
        register_harness(&mut supervisor, h.clone());

        supervisor.apply(&enabled_cfg("192.0.2.1")).await;
        let mut old_aborts = h.abort_handles();
        assert_eq!(old_aborts.len(), 1);

        let outcomes = supervisor.apply(&enabled_cfg("192.0.2.2")).await;
        assert_eq!(outcomes[0].result, EngineResult::Restarted);
        assert_eq!(h.peak_live(), 1);

        // The old, stop-ignoring task must have been aborted rather than detached.
        // Give the runtime a moment to deliver the abort, then the handle is finished.
        let old = old_aborts.remove(0);
        tokio::time::timeout(Duration::from_secs(1), async {
            while !old.is_finished() {
                tokio::task::yield_now().await;
            }
        })
        .await
        .expect("aborted task handle must finish");
        assert!(old.is_finished());
        assert_eq!(h.live(), 1);
        subscriptions(&global, 1).await;
    }

    #[tokio::test]
    async fn successor_is_spawned_only_after_predecessor_fully_exited() {
        // The strongest ordering check available from an injected double: a
        // generation marks an exit counter (via a Drop guard) when its task ends for
        // any reason, and the respawn closure records that counter at the instant the
        // successor is built. Every successor must therefore see one more completed
        // predecessor than the generation before it — proving no replacement is built
        // before the old task has actually run its teardown.
        let (global, _) = watch::channel(false);
        let mut supervisor = Supervisor::with_stop_timeout(global.clone(), Duration::from_secs(2));
        let exited = Arc::new(AtomicUsize::new(0));
        let exited_for_spawn = exited.clone();
        let exited_for_tasks = exited.clone();
        let exited_at_spawn = Arc::new(Mutex::new(Vec::<usize>::new()));
        let spawn_log = exited_at_spawn.clone();
        supervisor.register(
            "test-engine",
            Box::new(|cfg| Sig::new(cfg.router_id.is_some(), cfg.router_id.iter().cloned())),
            Box::new(move |_cfg, stop| {
                spawn_log
                    .lock()
                    .unwrap()
                    .push(exited_for_spawn.load(Ordering::SeqCst));
                let task_counter = exited_for_tasks.clone();
                let join = tokio::spawn(async move {
                    let _guard = ExitGuard(task_counter);
                    let mut stop = stop;
                    while !*stop.borrow_and_update() {
                        if stop.changed().await.is_err() {
                            return;
                        }
                    }
                    // Wind-down after observing stop, like a real engine flushing its
                    // goodbye, before the Drop guard runs.
                    tokio::time::sleep(Duration::from_millis(10)).await;
                });
                Some(SpawnOut {
                    join,
                    parked: vec![],
                })
            }),
        );

        supervisor.apply(&enabled_cfg("192.0.2.1")).await;
        supervisor.apply(&enabled_cfg("192.0.2.2")).await;
        supervisor.apply(&enabled_cfg("192.0.2.3")).await;

        let at_spawn = exited_at_spawn.lock().unwrap().clone();
        assert_eq!(at_spawn, vec![0, 1, 2]);

        // Stopping leaves the final generation exited as well, and nothing live.
        supervisor.apply(&disabled_cfg()).await;
        assert_eq!(exited.load(Ordering::SeqCst), 3);
        subscriptions(&global, 0).await;
    }

    /// Increments a shared counter when the generation task ends (normal or aborted).
    struct ExitGuard(Arc<AtomicUsize>);

    impl Drop for ExitGuard {
        fn drop(&mut self) {
            self.0.fetch_add(1, Ordering::SeqCst);
        }
    }

    #[tokio::test]
    async fn shutdown_aborts_a_task_that_ignores_the_grace_window() {
        let (global, _) = watch::channel(false);
        let h = Harness::new(Duration::from_millis(10), true);
        let mut supervisor =
            Supervisor::with_stop_timeout(global.clone(), Duration::from_millis(50));
        register_harness(&mut supervisor, h.clone());
        supervisor.apply(&enabled_cfg("192.0.2.1")).await;
        assert_eq!(h.live(), 1);

        // Shutdown flips the global signal; the stop-ignoring task would never end on
        // its own. join_all must abort it inside (or just after) the deadline.
        global.send(true).unwrap();
        let already_past = tokio::time::Instant::now() + Duration::from_millis(60);
        let finished =
            tokio::time::timeout(Duration::from_secs(2), supervisor.join_all(already_past)).await;
        assert!(finished.is_ok(), "join_all must return after aborting");
        assert_eq!(h.live(), 0);
        for slot in &supervisor.slots {
            assert!(slot.join.is_none());
            assert!(slot.stop.is_none());
            assert!(slot.relay.is_none());
            assert!(slot.parked.is_empty());
            assert!(slot.running.is_none());
        }
        subscriptions(&global, 0).await;
    }

    #[tokio::test]
    async fn failed_spawn_keeps_engine_stopped_and_a_later_reload_retries() {
        let (global, _) = watch::channel(false);
        let mut supervisor = Supervisor::new(global.clone());
        supervisor.register(
            "test-engine",
            Box::new(|cfg| Sig::new(cfg.router_id.is_some(), cfg.router_id.iter().cloned())),
            Box::new(|_, _| None),
        );

        // Required to run, but the configuration cannot be resolved: no generation.
        let outcomes = supervisor.apply(&enabled_cfg("192.0.2.1")).await;
        assert_eq!(outcomes[0].result, EngineResult::StartFailed);
        assert!(supervisor.slots[0].running.is_none());
        assert!(supervisor.slots[0].join.is_none());
        assert!(supervisor.slots[0].stop.is_none());
        assert!(supervisor.slots[0].relay.is_none());
        subscriptions(&global, 0).await;

        // Another SIGHUP while still unparseable is reported the same way and
        // still leaves nothing behind.
        let outcomes = supervisor.apply(&enabled_cfg("192.0.2.2")).await;
        assert_eq!(outcomes[0].result, EngineResult::StartFailed);
        subscriptions(&global, 0).await;

        // Replace the broken builder with a working one and retry on SIGHUP.
        register_harness(
            &mut supervisor,
            Harness::new(Duration::from_millis(5), false),
        );
        let outcomes = supervisor.apply(&enabled_cfg("192.0.2.3")).await;
        assert_eq!(outcomes[0].result, EngineResult::Started);
        assert!(supervisor.slots[0].running.is_some());
        subscriptions(&global, 1).await;
    }

    #[tokio::test]
    async fn outcomes_track_unchanged_remained_stopped_and_stopped() {
        let (global, _) = watch::channel(false);
        let mut supervisor = Supervisor::new(global.clone());
        register_harness(
            &mut supervisor,
            Harness::new(Duration::from_millis(5), false),
        );

        // Disabled and stays disabled.
        let outcomes = supervisor.apply(&disabled_cfg()).await;
        assert_eq!(outcomes[0].result, EngineResult::RemainedStopped);

        // Enabled: starts.
        let outcomes = supervisor.apply(&enabled_cfg("192.0.2.1")).await;
        assert_eq!(outcomes[0].result, EngineResult::Started);

        // Same signature: untouched.
        let outcomes = supervisor.apply(&enabled_cfg("192.0.2.1")).await;
        assert_eq!(outcomes[0].result, EngineResult::Unchanged);

        // Disabled again: stopped, and the slot really is empty afterwards.
        let outcomes = supervisor.apply(&disabled_cfg()).await;
        assert_eq!(outcomes[0].result, EngineResult::Stopped);
        assert!(supervisor.slots[0].running.is_none());
        assert!(supervisor.slots[0].join.is_none());
        assert!(supervisor.slots[0].stop.is_none());
        assert!(supervisor.slots[0].relay.is_none());
        subscriptions(&global, 0).await;
    }

    #[tokio::test]
    async fn shutdown_awaits_reload_spawned_generation_and_releases_everything() {
        let (global, _) = watch::channel(false);
        let h = Harness::new(Duration::from_millis(20), false);
        let mut supervisor = Supervisor::new(global.clone());
        register_harness(&mut supervisor, h.clone());

        // Start on one SIGHUP, restart on a second: the running generation is a
        // reload-spawned one that shutdown must still await.
        supervisor.apply(&enabled_cfg("192.0.2.1")).await;
        supervisor.apply(&enabled_cfg("192.0.2.2")).await;
        assert_eq!(h.live(), 1);

        global.send(true).unwrap();
        supervisor
            .join_all(tokio::time::Instant::now() + Duration::from_secs(1))
            .await;

        assert_eq!(h.live(), 0);
        for slot in &supervisor.slots {
            assert!(slot.join.is_none());
            assert!(slot.stop.is_none());
            assert!(slot.relay.is_none());
            assert!(slot.parked.is_empty());
            assert!(slot.running.is_none());
        }
        subscriptions(&global, 0).await;
    }

    #[tokio::test]
    async fn startup_spawned_generation_is_awaited_on_reload_and_shutdown() {
        let (global, _) = watch::channel(false);
        let h = Harness::new(Duration::from_millis(20), false);
        let mut supervisor = Supervisor::new(global.clone());
        register_harness(&mut supervisor, h.clone());

        // Simulate main's startup path: mark_started + attach_handle.
        let stop = supervisor.mark_started("test-engine", Sig::new(true, ["eth0"]));
        let live_counter = h.live.clone();
        let peak = h.peak_live.clone();
        h.spawned.fetch_add(1, Ordering::SeqCst);
        live_counter.fetch_add(1, Ordering::SeqCst);
        peak.fetch_max(1, Ordering::SeqCst);
        supervisor.attach_handle(
            "test-engine",
            tokio::spawn(async move {
                let _guard = LiveGuard(live_counter);
                let mut stop = stop;
                while !*stop.borrow_and_update() {
                    if stop.changed().await.is_err() {
                        break;
                    }
                }
            }),
        );
        assert_eq!(global.receiver_count(), 1);

        // A SIGHUP with a changed signature must stop the *startup* generation first
        // (awaiting its handle) before spawning its successor via the respawn closure.
        let outcomes = supervisor.apply(&enabled_cfg("192.0.2.9")).await;
        assert_eq!(outcomes[0].result, EngineResult::Restarted);
        assert_eq!(h.peak_live(), 1);
        assert_eq!(h.live(), 1);
        subscriptions(&global, 1).await;

        // Shutdown then awaits the reload-spawned successor.
        global.send(true).unwrap();
        supervisor
            .join_all(tokio::time::Instant::now() + Duration::from_secs(1))
            .await;
        assert_eq!(h.live(), 0);
        subscriptions(&global, 0).await;
    }

    #[tokio::test]
    async fn exited_startup_engine_and_failed_spawn_do_not_keep_subscriptions() {
        let (global, _) = watch::channel(false);
        let mut supervisor = Supervisor::new(global.clone());
        let startup = supervisor.mark_started("test-engine", Sig::new(true, ["eth0"]));
        assert_eq!(global.receiver_count(), 1);
        drop(startup);
        subscriptions(&global, 0).await;
        supervisor.register(
            "test-engine",
            Box::new(|_| Sig::new(true, ["eth1"])),
            Box::new(|_, _| None),
        );
        // The signature says the engine should run, but the respawn closure cannot
        // build it: report the failed start honestly and keep the slot empty.
        let outcomes = supervisor.apply(&wren_config::Config::default()).await;
        assert_eq!(outcomes[0].result, EngineResult::StartFailed);
        assert!(supervisor.slots[0].running.is_none());
        assert!(supervisor.slots[0].join.is_none());
        assert!(supervisor.slots[0].stop.is_none());
        assert!(supervisor.slots[0].relay.is_none());
        subscriptions(&global, 0).await;
    }

    #[tokio::test]
    async fn dropping_supervisor_cancels_relays_and_stops_active_engine() {
        let (global, _) = watch::channel(false);
        let mut supervisor = Supervisor::new(global.clone());
        let engine = supervisor.mark_started("test-engine", Sig::new(true, ["eth0"]));
        drop(supervisor);
        assert!(*engine.borrow());
        subscriptions(&global, 0).await;
    }

    #[tokio::test]
    async fn shutdown_already_set_before_relay_starts_is_delivered() {
        let (global, _) = watch::channel(true);
        let mut supervisor = Supervisor::new(global.clone());
        let mut engine = supervisor.mark_started("test-engine", Sig::new(true, ["eth0"]));
        tokio::time::timeout(Duration::from_secs(1), engine.wait_for(|stop| *stop))
            .await
            .unwrap()
            .unwrap();
        subscriptions(&global, 0).await;
    }

    // --- protocol enable/disable/restart planning -------------------------------

    #[test]
    fn plan_action_starts_a_newly_enabled_protocol() {
        let new = Sig::new(true, ["veth0"]);
        assert_eq!(plan_action(None, &new), Action::Start);
    }

    #[test]
    fn plan_action_stops_a_newly_disabled_protocol() {
        // The engine was running on veth0; the new config disables it entirely.
        let running = Sig::new(true, ["veth0"]);
        let new = Sig::new(false, Vec::<String>::new());
        assert_eq!(plan_action(Some(&running), &new), Action::Stop);
    }

    #[test]
    fn plan_action_restarts_on_interface_set_change() {
        let running = Sig::new(true, ["veth0"]);
        let new = Sig::new(true, ["veth0", "veth1"]);
        assert_eq!(plan_action(Some(&running), &new), Action::Restart);
    }

    #[test]
    fn plan_action_is_a_noop_when_nothing_changed() {
        // Same enabled state and interface set (order-independent) — no bounce.
        let running = Sig::new(true, ["veth1", "veth0"]);
        let new = Sig::new(true, ["veth0", "veth1"]);
        assert_eq!(plan_action(Some(&running), &new), Action::None);
        // And a protocol that was and stays disabled.
        let off = Sig::new(false, Vec::<String>::new());
        assert_eq!(plan_action(None, &off), Action::None);
    }

    // --- static-route reload delta ---------------------------------------------

    #[test]
    fn static_delta_reports_added_removed_and_changed_prefixes() {
        // Old set: two statics. New set: one unchanged, one with a changed next hop,
        // one dropped, one added. `diff_keyed` must classify each exactly once.
        let mut old: BTreeMap<String, String> = BTreeMap::new();
        old.insert("10.0.0.0/24".into(), "via 10.0.0.1".into());
        old.insert("10.0.1.0/24".into(), "via 10.0.0.1".into());
        old.insert("10.0.2.0/24".into(), "via 10.0.0.1".into());

        let mut new: BTreeMap<String, String> = BTreeMap::new();
        new.insert("10.0.0.0/24".into(), "via 10.0.0.1".into()); // unchanged
        new.insert("10.0.1.0/24".into(), "via 10.0.0.2".into()); // changed next hop
        new.insert("10.0.3.0/24".into(), "via 10.0.0.1".into()); // added
                                                                 // 10.0.2.0/24 removed

        let d = diff_keyed(&old, &new);
        assert_eq!(d.added, vec!["10.0.3.0/24".to_string()]);
        assert_eq!(d.removed, vec!["10.0.2.0/24".to_string()]);
        assert_eq!(d.changed, vec!["10.0.1.0/24".to_string()]);
        assert!(!d.is_empty());
    }

    #[test]
    fn static_delta_is_empty_for_an_identical_set() {
        let mut m: BTreeMap<String, String> = BTreeMap::new();
        m.insert("192.168.0.0/24".into(), "via 10.0.0.9".into());
        assert!(diff_keyed(&m, &m).is_empty());
    }

    // --- filter reload delta ----------------------------------------------------

    #[test]
    fn filter_delta_reports_changed_and_added_protocol_filters() {
        use wren_filter::Filter;
        // Model the router's per-protocol import filters keyed by protocol name (as
        // `filter_delta` does in `main`). A flipped default action for BGP is a
        // "changed"; a brand-new OSPF filter is "added".
        let mut old: BTreeMap<String, Filter> = BTreeMap::new();
        old.insert("bgp".into(), Filter::accept_all());
        let mut new: BTreeMap<String, Filter> = BTreeMap::new();
        new.insert("bgp".into(), Filter::reject_all()); // changed default action
        new.insert("ospf".into(), Filter::accept_all()); // added

        let d = diff_keyed(&old, &new);
        assert_eq!(d.added, vec!["ospf".to_string()]);
        assert!(d.removed.is_empty());
        assert_eq!(d.changed, vec!["bgp".to_string()]);
    }
}
