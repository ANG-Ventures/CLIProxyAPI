package auth

import (
	"context"
	"errors"
	"strings"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// retryElsewhereError is implemented by errors that say whether the request may be
// tried on another login. It is a separate question from IsRequestScoped, which only
// says not to blame the login that returned the error: a stream the upstream dropped
// early is nobody's fault and is still worth another login.
type retryElsewhereError interface {
	error
	RetryElsewhere() bool
}

// RetryElsewhere reports true for an upstream stream that closed before its first
// payload, so nothing has reached the caller yet.
func (e *Error) RetryElsewhere() bool {
	return e != nil && e.Code == "empty_stream"
}

func retryElsewhere(err error) bool {
	elsewhere, ok := errors.AsType[retryElsewhereError](err)
	return ok && elsewhere.RetryElsewhere()
}

// recordRequestDroppedAuths remembers the logins of a round that ended in a
// retry-elsewhere error, so the next round starts on a different one.
func recordRequestDroppedAuths(ctx context.Context, attempted map[string]struct{}) {
	set := requestAttemptedAuthsFromContext(ctx)
	if set == nil {
		return
	}
	set.mu.Lock()
	defer set.mu.Unlock()
	if set.droppedIDs == nil {
		set.droppedIDs = make(map[string]struct{}, len(attempted))
	}
	for id := range attempted {
		set.droppedIDs[id] = struct{}{}
	}
}

// pickNextMixedAvoidingDropped picks a login that has not dropped this request. The
// dropped ones stay in tried, so the round does not come back to them; only when
// nothing else can be picked are they released and one of them reused.
func (m *Manager) pickNextMixedAvoidingDropped(ctx context.Context, providers []string, routeModel string, pickOpts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, string, error) {
	var avoided []string
	if set := requestAttemptedAuthsFromContext(ctx); set != nil {
		set.mu.Lock()
		for id := range set.droppedIDs {
			if _, already := tried[id]; !already {
				tried[id] = struct{}{}
				avoided = append(avoided, id)
			}
		}
		set.mu.Unlock()
	}
	auth, executor, provider, errPick := m.pickNextMixedWithLazyDiscovery(ctx, providers, routeModel, pickOpts, tried)
	if len(avoided) == 0 {
		return auth, executor, provider, errPick
	}
	if errPick != nil {
		for _, id := range avoided {
			delete(tried, id)
		}
		auth, executor, provider, errPick = m.pickNextMixedWithLazyDiscovery(ctx, providers, routeModel, pickOpts, tried)
	}
	if errPick == nil && auth != nil {
		logEntryWithRequestID(ctx).Infof("retrying after the upstream dropped the request on %s (next %s)", strings.Join(avoided, ","), auth.ID)
	}
	return auth, executor, provider, errPick
}
