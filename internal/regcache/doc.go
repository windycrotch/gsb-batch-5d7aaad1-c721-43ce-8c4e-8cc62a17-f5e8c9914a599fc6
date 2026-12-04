// Package regcache is the registry cache of rfc GHA-006: one caching
// pull-through endpoint for every enabled registry and every runner, that
// caches public AND private images and serves cached content to a runner only
// after the upstream registry confirmed, with that runner's own credentials,
// that it may read the image.
//
// Runners reach it through containerd/BuildKit mirror entries with a path:
//
//	/v2/r/<runner-token>/<registry>/<repo...>/manifests/<ref>
//	/v2/r/<runner-token>/<registry>/<repo...>/blobs/<digest>
//
// The registry comes from the path and must be one of the configured
// registries (no host guessing, no requests to arbitrary hosts).
//
// Access rule, per request, acting as the runner:
//   - manifests: HEAD upstream with the runner's credentials (or anonymous);
//     upstream's status is returned as-is. On success the runner is granted
//     the digest and, once the body is known, everything it references.
//   - blobs: from cache only if granted to that runner for that repository;
//     otherwise fetched upstream with the runner's credentials (itself the
//     access check), streamed, hash-verified and stored.
//
// Runner tokens and relayed credentials live in memory only. The registry cache
// needs no Docker access and no privileges.
package regcache
