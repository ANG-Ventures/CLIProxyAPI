package executor

import (
	"context"
	"strings"
	"sync"

	"github.com/google/uuid"
)

// An attempt ID names one upstream model request on the wire (x-pool-route-id). It lives only in
// the request context and the attempt receipt; no usage record or queue row carries it.

type attemptScopeContextKey struct{}

// attemptScope holds the attempt ID of one provider execution. One execution can send several
// upstream requests (a plaintext resend, a socket resend, the phases of a composite model), and
// every request has its own ID, so the ID in force changes while the context stays the same.
type attemptScope struct {
	mu     sync.Mutex
	id     string
	sent   bool
	served bool
}

func attemptScopeFromContext(ctx context.Context) *attemptScope {
	if ctx == nil {
		return nil
	}
	scope, _ := ctx.Value(attemptScopeContextKey{}).(*attemptScope)
	return scope
}

// NewAttemptID mints an upstream attempt correlation ID: 32 lowercase hex (UUIDv4, no dashes).
func NewAttemptID() string {
	return strings.ReplaceAll(uuid.NewString(), "-", "")
}

// WithAttemptID attaches the upstream attempt correlation ID to the context. An empty ID detaches
// the context from an outer attempt.
func WithAttemptID(ctx context.Context, attemptID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, attemptScopeContextKey{}, &attemptScope{id: strings.TrimSpace(attemptID)})
}

// AttemptIDFromContext retrieves the ID of the latest upstream request of this attempt context,
// or the ID its first request will use.
func AttemptIDFromContext(ctx context.Context) string {
	scope := attemptScopeFromContext(ctx)
	if scope == nil {
		return ""
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	return scope.id
}

// BeginAttemptSend gives the model request about to be sent its own attempt ID. The first request
// uses the ID the context was created with; each later one gets a new ID. After ServeAttempt the
// ID is fixed, because the response already names it. Call it right before MarkUpstreamAttempt;
// tracked HTTP clients do so for every POST.
func BeginAttemptSend(ctx context.Context) {
	scope := attemptScopeFromContext(ctx)
	if scope == nil {
		return
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	if scope.id != "" && scope.sent && !scope.served {
		scope.id = NewAttemptID()
	}
	scope.sent = true
}

// SelectAttempt puts an earlier upstream request's ID back in force, for an execution that
// answers with that request's response rather than the latest one.
func SelectAttempt(ctx context.Context, attemptID string) {
	scope := attemptScopeFromContext(ctx)
	if scope == nil || attemptID == "" {
		return
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	if !scope.served {
		scope.id = attemptID
	}
}

// ServeAttempt fixes and returns the ID of the upstream request that serves the response.
func ServeAttempt(ctx context.Context) string {
	scope := attemptScopeFromContext(ctx)
	if scope == nil {
		return ""
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	scope.served = true
	return scope.id
}
