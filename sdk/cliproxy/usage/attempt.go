package usage

import (
	"context"
	"hash/maphash"
	"regexp"
	"strings"
	"sync"

	"github.com/google/uuid"
)

var (
	attemptIDPattern   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	executionIDPattern = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._:-]{7,127}$`)
)

// NewAttemptID mints an upstream attempt correlation ID: 32 lowercase hex (UUIDv4, no dashes).
func NewAttemptID() string {
	return strings.ReplaceAll(uuid.NewString(), "-", "")
}

// NormalizeAttemptID returns id, or "" when it is not 32 lowercase hex.
func NormalizeAttemptID(id string) string {
	id = strings.TrimSpace(id)
	if !attemptIDPattern.MatchString(id) {
		return ""
	}
	return id
}

// NormalizeExecutionID returns id, or a fresh UUID when it is not a well-formed row ID.
func NormalizeExecutionID(id string) string {
	id = strings.TrimSpace(id)
	if !executionIDPattern.MatchString(id) {
		return uuid.NewString()
	}
	return id
}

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
	scope, _ := ctx.Value(attemptIDContextKey{}).(*attemptScope)
	return scope
}

// WithAttemptID attaches the upstream attempt correlation ID to the context. It is distinct
// from the execution request ID: it never becomes a usage row's RequestID. An empty ID detaches
// the context from an outer attempt.
func WithAttemptID(ctx context.Context, attemptID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, attemptIDContextKey{}, &attemptScope{id: strings.TrimSpace(attemptID)})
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

// BeginAttemptSend returns the attempt ID of the upstream request about to be sent. The first
// request uses the ID the context was created with; each later one gets a new ID. After
// ServeAttempt the ID is fixed, because the response already names it.
func BeginAttemptSend(ctx context.Context) string {
	scope := attemptScopeFromContext(ctx)
	if scope == nil {
		return ""
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	if scope.id != "" && scope.sent && !scope.served {
		scope.id = NewAttemptID()
	}
	scope.sent = true
	return scope.id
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

// rowIDGeneration bounds publishedRowIDs: each ID is remembered for at least this many later ones.
const rowIDGeneration = 1 << 17

// rowIDLedger remembers recently published row identities as 64-bit hashes in two generations. A
// hash collision only costs a fresh execution ID or a dropped attempt ID, never a wrong one.
type rowIDLedger struct {
	mu                sync.Mutex
	seed              maphash.Seed
	current, previous map[uint64]struct{}
}

// publishedRowIDs is process-wide: every manager feeds the same downstream ledger.
var publishedRowIDs = rowIDLedger{seed: maphash.MakeSeed()}

// claim records id and reports whether this is its first use.
func (l *rowIDLedger) claim(kind byte, id string) bool {
	key := maphash.String(l.seed, string(kind)+id)
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, seen := l.current[key]; seen {
		return false
	}
	if _, seen := l.previous[key]; seen {
		return false
	}
	if l.current == nil || len(l.current) >= rowIDGeneration {
		l.previous, l.current = l.current, make(map[uint64]struct{})
	}
	l.current[key] = struct{}{}
	return true
}

// claimRowIdentity makes the record's IDs safe to key a row on: a well-formed execution ID not
// published before, and an attempt ID that is well formed and on no earlier row, or none.
func claimRowIdentity(record *Record) {
	record.RequestID = NormalizeExecutionID(record.RequestID)
	if !publishedRowIDs.claim('e', record.RequestID) {
		record.RequestID = uuid.NewString()
		publishedRowIDs.claim('e', record.RequestID)
	}
	record.AttemptID = NormalizeAttemptID(record.AttemptID)
	if record.AttemptID != "" && !publishedRowIDs.claim('a', record.AttemptID) {
		record.AttemptID = ""
	}
}
