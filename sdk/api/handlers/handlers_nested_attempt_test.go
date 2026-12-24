package handlers

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// nestedExecutor is a conductor-managed executor (as a plugin executor with credentials is) whose
// seat A makes a nested model call on seat B from inside its own attempt context.
type nestedExecutor struct {
	*modelExecutionCaptureExecutor
	handler            *BaseAPIHandler
	seatA, seatB       string
	outerModel         string
	dispatches, fails  bool
	outerID, nestedID  string
	nestedPrepareID    string
	nestedErr          string
	preparedInsideNest bool
}

func (e *nestedExecutor) ShouldPrepareRequestAuth(*coreauth.Auth) bool { return true }

func (e *nestedExecutor) PrepareRequestAuth(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	if auth.ID == e.seatB {
		e.preparedInsideNest = true
		e.nestedPrepareID = coreusage.AttemptIDFromContext(ctx)
	}
	return auth, nil
}

func (e *nestedExecutor) run(ctx context.Context, auth *coreauth.Auth, stream bool) error {
	if auth.ID == e.seatB {
		e.nestedID = coreusage.AttemptIDFromContext(ctx)
		coreexecutor.MarkUpstreamAttempt(ctx)
		return nil
	}
	e.outerID = coreusage.AttemptIDFromContext(ctx)
	if e.dispatches {
		coreexecutor.MarkUpstreamAttempt(ctx)
	}
	req := ModelExecutionRequest{
		EntryProtocol: "openai", ExitProtocol: "openai", Model: e.outerModel, Stream: stream,
		Body: []byte(fmt.Sprintf(`{"model":%q}`, e.outerModel)), AuthID: e.seatB,
	}
	if stream {
		nested, errMsg := e.handler.ExecuteModelStream(ctx, req)
		if errMsg != nil {
			e.nestedErr = errMsg.Error.Error()
		} else {
			for range nested.Chunks {
			}
		}
	} else if _, errMsg := e.handler.ExecuteModel(ctx, req); errMsg != nil {
		e.nestedErr = errMsg.Error.Error()
	}
	if e.fails {
		return &coreauth.Error{Code: "outer_failed", Message: "outer failed", HTTPStatus: http.StatusBadRequest}
	}
	return nil
}

func (e *nestedExecutor) Execute(ctx context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	if err := e.run(ctx, auth, false); err != nil {
		return coreexecutor.Response{}, err
	}
	return coreexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *nestedExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	if err := e.run(ctx, auth, true); err != nil {
		return nil, err
	}
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("ok")}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

// A nested conductor call runs inside the outer attempt's context. It must mint its own attempt,
// leave the outer id out of its credential preparation, and never write to the outer answer.
func TestWireIdentityNestedConductorCallKeepsOuterAttempt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name              string
			dispatches, fails bool
		}{
			{"outer served", true, false},
			{"outer failed after the nested call", true, true},
			{"outer never dispatched", false, false},
		} {
			t.Run(fmt.Sprintf("stream=%t/%s", stream, tc.name), func(t *testing.T) {
				model := "nested-attempt-" + strings.ReplaceAll(tc.name, " ", "-") + fmt.Sprint(stream)
				prefix := model + "-"
				handler, seatAIndex, _ := newNestedReceiptRig(t, prefix, model)
				executor := &nestedExecutor{
					modelExecutionCaptureExecutor: &modelExecutionCaptureExecutor{provider: nestedReceiptProvider},
					handler:                       handler, outerModel: model, seatA: prefix + "seat-a", seatB: prefix + "seat-b",
					dispatches: tc.dispatches, fails: tc.fails,
				}
				handler.AuthManager.RegisterExecutor(executor)

				e := gin.New()
				e.Use(logging.CPATraceIDMiddleware())
				e.POST("/v1/chat/completions", func(c *gin.Context) {
					ctx := context.WithValue(c.Request.Context(), "gin", c)
					raw := []byte(fmt.Sprintf(`{"model":%q}`, model))
					ctx = WithPinnedAuthID(ctx, executor.seatA)
					if !stream {
						if _, _, errMsg := handler.ExecuteWithAuthManager(ctx, "openai", model, raw, ""); errMsg != nil {
							c.JSON(http.StatusBadGateway, gin.H{"error": errMsg.Error.Error()})
							return
						}
						c.Data(http.StatusOK, "application/json", []byte("{}"))
						return
					}
					data, _, errs := handler.ExecuteStreamWithAuthManager(ctx, "openai", model, raw, "")
					if data != nil {
						for range data {
						}
					}
					for errMsg := range errs {
						if errMsg != nil {
							c.JSON(http.StatusBadGateway, gin.H{"error": errMsg.Error.Error()})
							return
						}
					}
					c.Data(http.StatusOK, "text/event-stream", []byte("ok"))
				})
				resp := postNestedReceipt(t, e)
				if (resp.StatusCode == http.StatusOK) == tc.fails {
					t.Fatalf("status %d", resp.StatusCode)
				}
				if executor.nestedErr != "" || executor.nestedID == "" || !executor.preparedInsideNest {
					t.Fatalf("nested call did not run: id=%q prepared=%t err=%q", executor.nestedID, executor.preparedInsideNest, executor.nestedErr)
				}
				if executor.nestedID == executor.outerID {
					t.Fatalf("nested call shares the outer attempt id %s", executor.outerID)
				}
				if executor.nestedPrepareID != "" {
					t.Errorf("nested credential preparation carries attempt id %q (outer %q)", executor.nestedPrepareID, executor.outerID)
				}
				wantServed, wantRoute := seatAIndex, executor.outerID
				if tc.fails {
					wantServed = logging.CPAServedByNone
				}
				if !tc.dispatches {
					wantServed, wantRoute = "", ""
				}
				if got := resp.Header.Get(logging.CPAServedByHeader); got != wantServed {
					t.Errorf("served-by = %q, want %q", got, wantServed)
				}
				if got := resp.Header.Get(logging.CPARouteIDHeader); got != wantRoute {
					t.Errorf("route id = %q, want outer attempt %q (nested %q)", got, wantRoute, executor.nestedID)
				}
			})
		}
	}
}
