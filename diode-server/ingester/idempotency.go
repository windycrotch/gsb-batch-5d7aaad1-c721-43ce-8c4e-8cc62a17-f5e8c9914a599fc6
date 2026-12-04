package ingester

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// DefaultIdempotencyTTL is the lifetime of a request deduplication record
// when Config.IdempotencyTTL is zero or negative. SDK retries caused by
// network jitter happen within minutes, while the reconciler drains the
// stream promptly; a 24h window comfortably covers retries and ambiguous
// shutdown writes without suppressing genuinely new batches that reuse an
// Id (request Ids are UUIDs, so reuse is not expected).
const DefaultIdempotencyTTL = 24 * time.Hour

// idempotencyKeyPrefix namespaces the dedup records in the same Redis DB
// as the ingest stream. The key value is the Stream message ID produced by
// the winning XADD, which is useful for cross-referencing logs and traces.
const idempotencyKeyPrefix = "diode:ingest:idempotency:"

// streamField is one ordered Stream field/value pair. The order is only used
// to build the XADD argument list deterministically; the reconciler reads
// fields by name.
type streamField struct {
	key   string
	value any
}

// idempotencyKey returns the Redis key holding the dedup record for a
// request Id. Request Ids are opaque SDK-generated strings and Redis keys
// are binary-safe, so no hashing or escaping is required.
func idempotencyKey(requestID string) string {
	return idempotencyKeyPrefix + requestID
}

// idempotentAppendScript atomically deduplicates a request and appends its
// Stream message. It runs as a single Redis EVAL, so Redis executes the
// check, the XADD and the marker SET without interleaving any other command
// (including concurrent same-Id requests from other ingester replicas).
//
// KEYS[1] = dedup key for IngestRequest.Id
// ARGV[1] = stream ID
// ARGV[2] = dedup TTL in milliseconds (positive integer)
// ARGV[3..] = alternating XADD field name / value pairs
//
// Returns 0 when a dedup record already exists: no XADD is performed and
// the caller replays the success response. Returns 1 when this invocation
// performed the XADD and committed the dedup marker with its TTL.
//
// Failure semantics:
//   - If XADD fails (Redis OOM, etc.), redis.call raises and the script
//     aborts before the marker SET, so the Id is not occupied and a later
//     same-Id request can write normally.
//   - If the script executes but the reply is lost on the way back (e.g. a
//     connection reset during shutdown), the marker is already committed
//     together with the Stream entry. The SDK retry therefore observes the
//     marker and is deduplicated instead of appending a second message.
var idempotentAppendScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 then
	return 0
end

local xaddArgs = { 'XADD', ARGV[1], '*' }
for i = 3, #ARGV, 2 do
	xaddArgs[#xaddArgs + 1] = ARGV[i]
	xaddArgs[#xaddArgs + 1] = ARGV[i + 1]
end

local messageID = redis.call(unpack(xaddArgs))
redis.call('SET', KEYS[1], messageID, 'PX', ARGV[2])

return 1
`)

// idempotencyTTLMillis resolves the configured dedup TTL to a positive
// millisecond value suitable for the PX option. A sub-millisecond or
// non-positive configuration falls back to DefaultIdempotencyTTL rather
// than issuing an invalid PX 0 (which Redis rejects).
func (c *Component) idempotencyTTLMillis() int64 {
	if ms := c.config.IdempotencyTTL.Milliseconds(); ms > 0 {
		return ms
	}
	return DefaultIdempotencyTTL.Milliseconds()
}

// appendIngestIdempotent runs the atomic dedup+append script. It returns
// duplicate=true when a previously committed request with the same Id was
// found and no new Stream message was written. The returned error is the
// raw Redis/script error; callers apply the existing OOM/Internal mapping.
func (c *Component) appendIngestIdempotent(ctx context.Context, streamID, requestID string, fields []streamField) (duplicate bool, err error) {
	args := make([]any, 0, 2+len(fields)*2)
	args = append(args, streamID, c.idempotencyTTLMillis())
	for _, field := range fields {
		args = append(args, field.key, field.value)
	}

	written, err := idempotentAppendScript.Run(ctx, c.redisStreamClient,
		[]string{idempotencyKey(requestID)}, args...,
	).Int64()
	if err != nil {
		return false, err
	}
	return written == 0, nil
}
