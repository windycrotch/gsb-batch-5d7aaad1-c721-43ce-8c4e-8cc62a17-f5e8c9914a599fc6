// Package dnsfwd is the runner DNS forwarder (rfc GHA-018): a caching,
// retrying resolver the runners use instead of forwarding straight to the
// host's upstream servers.
//
// Per query (Resolver.Handle):
//
//  1. admit: only sources on the runner subnet (or registered runners);
//     anything else is REFUSED.
//  2. cache: one LRU cache for everyone, keyed by (name, type, class, DO).
//     Answers are cached unfiltered; the AAAA policy is applied on the way out.
//  3. coalesce: identical in-flight lookups share one upstream query.
//  4. upstream: per attempt a timeout, attempts rotate across the servers;
//     SERVFAIL, REFUSED and timeouts move on, a truncated UDP answer is
//     retried over TCP. Never a partial answer.
//  5. failure: an expired entry within serveStale is answered (TTL 30 s,
//     RFC 8767), else SERVFAIL.
//  6. AAAA policy of the client's runner config (registry: onlyIfNoA,
//     strip, pass), so a lost A answer can't turn into an IPv6-only answer
//     on the IPv4-only runner network.
//
// Upstreams, timeouts and the cache are host-wide; the client's runner
// config only selects its AAAA policy and its metrics labels, so a job
// faking another runner's address gains nothing (rfc GHA-018 §6).
package dnsfwd
