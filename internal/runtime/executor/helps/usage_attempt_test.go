package helps

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// Publish would also drop a repeated attempt id, but only from the later row. The side row must
// never claim it, whichever row is delivered first.
func TestSideRowsNeverClaimTheAttempt(t *testing.T) {
	attempt := usage.NewAttemptID()
	reporter := NewUsageReporter(usage.WithAttemptID(context.Background(), attempt), "codex", "main-model", nil)
	side, ok := reporter.buildAdditionalModelRecord("image-model", usage.Detail{TotalTokens: 7})
	if !ok || side.AttemptID != "" {
		t.Fatalf("side row ok=%t attempt id = %q", ok, side.AttemptID)
	}
	if main := reporter.buildRecord(usage.Detail{TotalTokens: 2}, false); main.AttemptID != attempt || main.RequestID == side.RequestID {
		t.Fatalf("main row attempt id = %q, want %q", main.AttemptID, attempt)
	}
}
