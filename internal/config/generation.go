package config

import "context"

// generationPinKey carries the exact Config generation a request is bound to
// through downstream AWS calls that otherwise resolve the live provider.
type generationPinKey struct{}

// WithPinnedConfig binds ctx to cfg for the duration of one request attempt.
// The pinned snapshot is immutable after publication, so account allow-list,
// cross-account tag reads and other consumer config resolution stay on the same
// generation as extraction and authorization even when a reload swaps the
// provider's current pointer mid-request.
func WithPinnedConfig(ctx context.Context, cfg *Config) context.Context {
	if ctx == nil || cfg == nil {
		return ctx
	}
	return context.WithValue(ctx, generationPinKey{}, cfg)
}

// PinnedConfigFromContext returns the request-pinned generation, or nil when
// the call runs outside a pinned request (startup warm-ups, background work).
func PinnedConfigFromContext(ctx context.Context) *Config {
	if ctx == nil {
		return nil
	}
	cfg, _ := ctx.Value(generationPinKey{}).(*Config)
	return cfg
}
