package sandbox

import "context"

type startedKey struct{}

// WithStartedCallback registers a notification for when the agent container is
// running. The callback runs synchronously and should not block sandbox startup.
func WithStartedCallback(ctx context.Context, started func()) context.Context {
	return context.WithValue(ctx, startedKey{}, started)
}

func notifyStarted(ctx context.Context) {
	if started, _ := ctx.Value(startedKey{}).(func()); started != nil {
		started()
	}
}
