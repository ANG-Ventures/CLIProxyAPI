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

// AttemptReceipt receives wire-identity facts about upstream attempts. Dispatched fires each time
// an upstream model request reaches a transport boundary. Served fires once an attempt is confirmed
// serving: a non-stream success, or a stream whose first payload is being handed downstream.
// Implementations must be safe for concurrent use and after the originating HTTP context is released.
//
// The receipt travels only in the request context, never in execution metadata: metadata is handed
// to plugins, and a plugin that can see the receipt can answer differently because of it.
type AttemptReceipt interface {
	Dispatched(attemptID string)
	Served(authIndex, attemptID string)
}

type attemptReceiptContextKey struct{}

// offeredAttemptReceipt is a receipt on its way to the conductor. Until the conductor accepts it,
// AttemptReceiptFromContext does not return it.
type offeredAttemptReceipt struct{ receipt AttemptReceipt }

// OfferAttemptReceipt hands receipt to the conductor call that ctx is passed to. Use the returned
// context for that call only.
func OfferAttemptReceipt(ctx context.Context, receipt AttemptReceipt) context.Context {
	if receipt == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, attemptReceiptContextKey{}, offeredAttemptReceipt{receipt})
}

// AcceptAttemptReceipt binds the offered receipt to ctx. It is called on conductor entry and arms a
// receipt that supports it (Arm()), so only requests that reach the conductor can answer served-by
// none. Without an offer, a receipt accepted by an outer request is hidden: a nested call must
// never write to the outer request's answer.
func AcceptAttemptReceipt(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	offer, offered := ctx.Value(attemptReceiptContextKey{}).(offeredAttemptReceipt)
	if !offered {
		if AttemptReceiptFromContext(ctx) != nil {
			ctx = context.WithValue(ctx, attemptReceiptContextKey{}, nil)
		}
		return ctx
	}
	if armer, okArm := offer.receipt.(interface{ Arm() }); okArm {
		armer.Arm()
	}
	return context.WithValue(ctx, attemptReceiptContextKey{}, offer.receipt)
}

// AttemptReceiptFromContext returns the receipt bound by AcceptAttemptReceipt, if any.
func AttemptReceiptFromContext(ctx context.Context) AttemptReceipt {
	if ctx == nil {
		return nil
	}
	receipt, _ := ctx.Value(attemptReceiptContextKey{}).(AttemptReceipt)
	return receipt
}

// WithoutAttempt hides the attempt ID and the receipt from everything ctx is passed to. The plugin
// host applies it to every context it hands to an executor plugin. The upstream attempt tracker
// stays, so a request the plugin sends through the host is still reported to the receipt.
func WithoutAttempt(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	if ctx.Value(attemptReceiptContextKey{}) != nil {
		ctx = context.WithValue(ctx, attemptReceiptContextKey{}, nil)
	}
	if attemptScopeFromContext(ctx) != nil {
		ctx = context.WithValue(ctx, attemptScopeContextKey{}, nil)
	}
	return ctx
}
