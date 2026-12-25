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

// excludeDroppedLogins adds the logins that dropped this request to tried at the start
// of a round, so the round moves to another one. It returns the ones it added.
func excludeDroppedLogins(ctx context.Context, tried map[string]struct{}) []string {
	set := requestAttemptedAuthsFromContext(ctx)
	if set == nil {
		return nil
	}
	set.mu.Lock()
	defer set.mu.Unlock()
	var dropped []string
	for id := range set.droppedIDs {
		if _, already := tried[id]; !already {
			tried[id] = struct{}{}
			dropped = append(dropped, id)
		}
	}
	return dropped
}

// pickNextMixedAvoidingDropped picks a login that has not dropped this request. When
// nothing else can be picked and the round has not called a login yet, the dropped ones
// are released, once per round, and one of them is reused.
func (m *Manager) pickNextMixedAvoidingDropped(ctx context.Context, providers []string, routeModel string, pickOpts cliproxyexecutor.Options, tried, attempted map[string]struct{}, dropped *[]string) (*Auth, ProviderExecutor, string, error) {
	auth, executor, provider, errPick := m.pickNextMixedWithLazyDiscovery(ctx, providers, routeModel, pickOpts, tried)
	if len(*dropped) == 0 || len(attempted) > 0 {
		return auth, executor, provider, errPick
	}
	avoided := *dropped
	if errPick != nil {
		*dropped = nil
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
