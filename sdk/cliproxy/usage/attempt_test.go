package usage

import (
	"context"
	"fmt"
	"hash/maphash"
	"testing"
)

func TestAttemptScopeGivesEachSendItsOwnID(t *testing.T) {
	first := NewAttemptID()
	ctx := WithAttemptID(context.Background(), first)
	if got := BeginAttemptSend(ctx); got != first || AttemptIDFromContext(ctx) != first {
		t.Fatalf("first send = %q, want the context's id %q", got, first)
	}
	second := BeginAttemptSend(ctx)
	if second == first || NormalizeAttemptID(second) != second || AttemptIDFromContext(ctx) != second {
		t.Fatalf("second send = %q after %q", second, first)
	}

	SelectAttempt(ctx, first)
	if got := ServeAttempt(ctx); got != first {
		t.Fatalf("served = %q, want the selected send %q", got, first)
	}
	// The response names the served id: neither a late send nor a late choice may move it.
	SelectAttempt(ctx, second)
	if got := BeginAttemptSend(ctx); got != first || AttemptIDFromContext(ctx) != first {
		t.Fatalf("send after serving = %q, want %q", got, first)
	}
}

func TestAttemptScopeDetachesFromOuterAttempt(t *testing.T) {
	outer := WithAttemptID(context.Background(), NewAttemptID())
	inner := WithAttemptID(outer, "")
	for _, ctx := range []context.Context{inner, context.Background(), nil} {
		BeginAttemptSend(ctx)
		if a, b := BeginAttemptSend(ctx), AttemptIDFromContext(ctx); a != "" || b != "" || ServeAttempt(ctx) != "" {
			t.Fatalf("detached context has attempt id %q / %q", a, b)
		}
	}
}

func TestRowIDLedgerForgetsOnlyOldIDs(t *testing.T) {
	ledger := rowIDLedger{seed: maphash.MakeSeed()}
	for i := range rowIDGeneration + 1 {
		if !ledger.claim('e', fmt.Sprint("execution-", i)) {
			t.Fatalf("id %d refused on first use", i)
		}
	}
	if ledger.claim('e', "execution-0") {
		t.Fatal("an id one generation old was accepted again")
	}
	if !ledger.claim('a', "execution-0") {
		t.Fatal("attempt and execution ids share a namespace")
	}
	if entries := len(ledger.current) + len(ledger.previous); entries > 2*rowIDGeneration {
		t.Fatalf("ledger holds %d entries", entries)
	}
}
