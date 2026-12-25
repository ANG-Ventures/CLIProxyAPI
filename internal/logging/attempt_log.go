package logging

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

// AttemptLogEvent is the `event` value of an attempt line.
const AttemptLogEvent = "upstream_attempt"

// attemptRawField marks a log entry whose message LogFormatter writes as is, so the line is plain JSON.
const attemptRawField = "attempt_log_raw"

// statusClientClosedRequest is the status of an attempt that was still open when its request ended.
const statusClientClosedRequest = 499

const maxAttemptSessionValue = 256

// attemptSessionHeaders are the headers a caller names its session with. They hold ids, never credentials.
var attemptSessionHeaders = []string{
	"x-hermes-session", "x-claude-code-session-id", "session-id", "session_id", "thread-id", "thread_id",
	"x-session-id", "x-http-session-id", "x-session-affinity", "x-slot-session-id", "x-conversation-id", "x-thread-id",
}

var attemptLogEnabled atomic.Bool

// SetAttemptLogEnabled switches the attempt lines (config `attempt-log`, off by default).
// A request keeps the setting it started with.
func SetAttemptLogEnabled(enabled bool) {
	if attemptLogEnabled.Swap(enabled) != enabled {
		log.Infof("attempt log enabled=%t", enabled)
	}
}

// AttemptUsage is what the upstream reported for one attempt. Input includes cached tokens and output includes
// reasoning tokens. A count that was not reported is null, never 0.
type AttemptUsage struct {
	Input  *int64 `json:"input"`
	Cached *int64 `json:"cached"`
	Output *int64 `json:"output"`
	Total  *int64 `json:"total"`
}

// AttemptResult is the outcome of one attempt.
type AttemptResult struct {
	Status      int
	Stream      bool
	AskedModel  string
	ServedModel string
	Usage       *AttemptUsage
}

type attemptLine struct {
	Event       string            `json:"event"`
	TS          string            `json:"ts"`
	RequestID   string            `json:"request_id"`
	Path        string            `json:"path"`
	Status      int               `json:"status"`
	Stream      bool              `json:"stream"`
	AskedModel  string            `json:"asked_model"`
	ServedModel *string           `json:"served_model"`
	Session     map[string]string `json:"session"`
	Usage       *AttemptUsage     `json:"usage"`
}

type attemptLogKey struct{}

// AttemptLog writes one JSON line per upstream attempt of one request.
type AttemptLog struct {
	requestID string
	path      string
	session   map[string]string

	mu   sync.Mutex
	open map[*Attempt]struct{}
}

// Attempt is one upstream attempt. Its line is written once: by End, or by AttemptLog.Close when the request
// ended first (an executor whose caller hung up may return without reporting anything).
type Attempt struct {
	owner    *AttemptLog
	describe func() (result AttemptResult, sent bool)
}

// newAttemptLog returns nil, on which every method is a no-op, while the switch is off.
func newAttemptLog(requestID string, request *http.Request) *AttemptLog {
	if !attemptLogEnabled.Load() || request == nil || request.URL == nil {
		return nil
	}
	l := &AttemptLog{requestID: requestID, path: request.URL.Path, open: make(map[*Attempt]struct{})}
	for name, values := range request.Header {
		for _, known := range attemptSessionHeaders {
			if !strings.EqualFold(name, known) || len(values) == 0 {
				continue
			}
			if value := values[0]; value != "" && len(value) <= maxAttemptSessionValue && strings.IndexFunc(value, unicode.IsControl) < 0 {
				if l.session == nil {
					l.session = make(map[string]string)
				}
				l.session[known] = value
			}
		}
	}
	return l
}

func withAttemptLog(ctx context.Context, l *AttemptLog) context.Context {
	if l == nil {
		return ctx
	}
	return context.WithValue(ctx, attemptLogKey{}, l)
}

// InheritAttemptLog carries the request's attempt log from the HTTP request context into an execution context.
func InheritAttemptLog(ctx, requestCtx context.Context) context.Context {
	return withAttemptLog(ctx, attemptLogFrom(requestCtx))
}

func attemptLogFrom(ctx context.Context) *AttemptLog {
	if ctx == nil {
		return nil
	}
	l, _ := ctx.Value(attemptLogKey{}).(*AttemptLog)
	return l
}

// BeginAttempt registers an attempt with the request's log. describe gives its state should the request end first;
// an attempt that was never sent upstream then gets no line. Returns nil when the request has no attempt log.
func BeginAttempt(ctx context.Context, describe func() (AttemptResult, bool)) *Attempt {
	l := attemptLogFrom(ctx)
	if l == nil {
		return nil
	}
	a := &Attempt{owner: l, describe: describe}
	l.mu.Lock()
	l.open[a] = struct{}{}
	l.mu.Unlock()
	return a
}

// End writes the line of a finished attempt.
func (a *Attempt) End(result AttemptResult) {
	if a == nil {
		return
	}
	a.owner.mu.Lock()
	_, open := a.owner.open[a]
	delete(a.owner.open, a)
	a.owner.mu.Unlock()
	if open {
		a.owner.write(result)
	}
}

// Close writes the lines of the attempts that were still open when the request ended, with no usage.
func (l *AttemptLog) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	open := l.open
	l.open = make(map[*Attempt]struct{})
	l.mu.Unlock()
	for a := range open {
		if result, sent := a.describe(); sent {
			result.Status, result.Usage = statusClientClosedRequest, nil
			l.write(result)
		}
	}
}

func (l *AttemptLog) write(result AttemptResult) {
	line := attemptLine{
		Event: AttemptLogEvent, TS: time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		RequestID: l.requestID, Path: l.path, Status: result.Status, Stream: result.Stream,
		AskedModel: result.AskedModel, Session: l.session, Usage: result.Usage,
	}
	if result.ServedModel != "" {
		line.ServedModel = &result.ServedModel
	}
	raw, err := json.Marshal(line)
	if err != nil {
		log.WithError(err).Error("attempt log: failed to encode line")
		return
	}
	log.WithField("request_id", l.requestID).WithField(attemptRawField, true).Info(string(raw))
}
