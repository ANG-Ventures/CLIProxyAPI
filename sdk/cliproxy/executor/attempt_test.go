package executor

import (
	"context"
	"regexp"
	"testing"
)

func TestAttemptScopeGivesEachSendItsOwnID(t *testing.T) {
	first := NewAttemptID()
	ctx := WithAttemptID(context.Background(), first)
	if BeginAttemptSend(ctx); AttemptIDFromContext(ctx) != first {
		t.Fatalf("first send = %q, want the context's id %q", AttemptIDFromContext(ctx), first)
	}
	BeginAttemptSend(ctx)
	second := AttemptIDFromContext(ctx)
	if second == first || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(second) {
		t.Fatalf("second send = %q after %q", second, first)
	}

	SelectAttempt(ctx, first)
	if got := ServeAttempt(ctx); got != first {
		t.Fatalf("served = %q, want the selected send %q", got, first)
	}
	// The response names the served id: neither a late send nor a late choice may move it.
	SelectAttempt(ctx, second)
	if BeginAttemptSend(ctx); AttemptIDFromContext(ctx) != first {
		t.Fatalf("send after serving = %q, want %q", AttemptIDFromContext(ctx), first)
	}
}

func TestAttemptScopeDetachesFromOuterAttempt(t *testing.T) {
	outer := WithAttemptID(context.Background(), NewAttemptID())
	inner := WithAttemptID(outer, "")
	for _, ctx := range []context.Context{inner, context.Background(), nil} {
		BeginAttemptSend(ctx)
		BeginAttemptSend(ctx)
		if id := AttemptIDFromContext(ctx); id != "" || ServeAttempt(ctx) != "" {
			t.Fatalf("detached context has attempt id %q", id)
		}
	}
}
