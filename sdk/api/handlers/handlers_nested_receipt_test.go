package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Inert fixtures only: an in-process executor that marks a model dispatch, synthetic auth IDs.

const nestedReceiptProvider = "nested-receipt-provider"

// newNestedReceiptRig registers seat A (preferred) and seat B for model on an executor that
// reports every call as an upstream model dispatch. It returns the handler and both seat indexes.
func newNestedReceiptRig(t *testing.T, prefix, model string) (*BaseAPIHandler, string, string) {
	t.Helper()
	executor := &modelExecutionCaptureExecutor{
		provider: nestedReceiptProvider,
		execute: func(ctx context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
			coreexecutor.MarkUpstreamAttempt(ctx)
			return coreexecutor.Response{Payload: []byte(`{"seat":"` + auth.ID + `"}`)}, nil
		},
		stream: func(ctx context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			coreexecutor.MarkUpstreamAttempt(ctx)
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{Payload: []byte(auth.ID)}
			close(chunks)
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	indexes := make([]string, 0, 2)
	for i, seat := range []string{"seat-a", "seat-b"} {
		auth := &coreauth.Auth{
			ID:         prefix + seat,
			Provider:   nestedReceiptProvider,
			Status:     coreauth.StatusActive,
			Attributes: map[string]string{"priority": fmt.Sprint(100 - 100*i)},
		}
		if _, err := manager.Register(context.Background(), auth); err != nil {
			t.Fatalf("manager.Register(): %v", err)
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
		id := auth.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		registered, _ := manager.GetByID(auth.ID)
		indexes = append(indexes, registered.EnsureIndex())
	}
	return NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager), indexes[0], indexes[1]
}

// nestedSideCallInterceptor is a response interceptor that makes a side model call on seat B
// and leaves the outer answer unchanged.
type nestedSideCallInterceptor struct {
	handler  *BaseAPIHandler
	model    string
	seatB    string
	sideCall bool
	sideErr  string
}

func (h *nestedSideCallInterceptor) InterceptRequestBeforeAuth(_ context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{Headers: cloneHeader(req.Headers), Body: cloneBytes(req.Body)}
}

func (h *nestedSideCallInterceptor) InterceptRequestAfterAuth(_ context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{Headers: cloneHeader(req.Headers), Body: cloneBytes(req.Body)}
}

func (h *nestedSideCallInterceptor) InterceptResponse(ctx context.Context, req pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
	if !h.sideCall {
		h.sideCall = true
		if _, errMsg := h.handler.ExecuteModel(ctx, ModelExecutionRequest{
			EntryProtocol: "openai", ExitProtocol: "openai", Model: h.model,
			Body: []byte(fmt.Sprintf(`{"model":%q}`, h.model)), AuthID: h.seatB,
		}); errMsg != nil {
			h.sideErr = errMsg.Error.Error()
		}
	}
	return pluginapi.ResponseInterceptResponse{Headers: cloneHeader(req.ResponseHeaders), Body: cloneBytes(req.Body)}
}

func (h *nestedSideCallInterceptor) InterceptStreamChunk(_ context.Context, req pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
	return pluginapi.StreamChunkInterceptResponse{Headers: cloneHeader(req.ResponseHeaders), Body: cloneBytes(req.Body)}
}

func postNestedReceipt(t *testing.T, e *gin.Engine) *http.Response {
	t.Helper()
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp
}

// A response interceptor's side call on seat B must not rewrite the outer answer's receipt:
// the 200 names seat A, which served the outer request, never seat B.
func TestWireIdentityInterceptorSideCallKeepsOuterSeat(t *testing.T) {
	gin.SetMode(gin.TestMode)
	model := "nested-receipt-interceptor-model"
	prefix := "nested-receipt-interceptor-"
	handler, seatA, seatB := newNestedReceiptRig(t, prefix, model)
	host := &nestedSideCallInterceptor{handler: handler, model: model, seatB: prefix + "seat-b"}
	handler.SetPluginHost(host)

	e := gin.New()
	e.Use(logging.CPATraceIDMiddleware())
	e.POST("/v1/chat/completions", func(c *gin.Context) {
		ctx := context.WithValue(c.Request.Context(), "gin", c)
		body, _, errMsg := handler.ExecuteWithAuthManager(ctx, "openai", model, []byte(fmt.Sprintf(`{"model":%q}`, model)), "")
		if errMsg != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": errMsg.Error.Error()})
			return
		}
		c.Data(http.StatusOK, "application/json", body)
	})
	resp := postNestedReceipt(t, e)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if !host.sideCall || host.sideErr != "" {
		t.Fatalf("interceptor side call ran=%v err=%q", host.sideCall, host.sideErr)
	}
	got := resp.Header.Get(logging.CPAServedByHeader)
	if got == seatB {
		t.Fatalf("outer answer names the side call's seat B %q (seat A %q served the request)", got, seatA)
	}
	if got != seatA {
		t.Fatalf("served-by %q, want outer seat A %q", got, seatA)
	}
}

// nestedCallPluginHost is a direct executor plugin that answers itself after a nested model call
// on seat B.
type nestedCallPluginHost struct {
	handlerDirectExecutorRouteHost
	handler   *BaseAPIHandler
	model     string
	seatB     string
	nestedErr string
	nested    bool
}

func (h *nestedCallPluginHost) nestedRequest(stream bool) ModelExecutionRequest {
	return ModelExecutionRequest{
		EntryProtocol: "openai", ExitProtocol: "openai", Model: h.model, Stream: stream,
		Body: []byte(fmt.Sprintf(`{"model":%q}`, h.model)), AuthID: h.seatB,
	}
}

func (h *nestedCallPluginHost) ExecutePluginExecutor(ctx context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	h.nested = true
	if _, errMsg := h.handler.ExecuteModel(ctx, h.nestedRequest(false)); errMsg != nil {
		h.nestedErr = errMsg.Error.Error()
	}
	return coreexecutor.Response{Payload: []byte("plugin-ok")}, nil
}

func (h *nestedCallPluginHost) ExecutePluginExecutorStream(ctx context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	h.nested = true
	stream, errMsg := h.handler.ExecuteModelStream(ctx, h.nestedRequest(true))
	if errMsg != nil {
		h.nestedErr = errMsg.Error.Error()
	} else {
		for range stream.Chunks {
		}
	}
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("plugin-ok")}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

// A direct plugin answer never enters the conductor for the outer request, so it names no seat,
// even when the plugin makes a nested model call that seat B serves.
func TestWireIdentityPluginNestedCallCarriesNoSeat(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "nonstream", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			outerModel := "nested-receipt-plugin-outer-" + name
			innerModel := "nested-receipt-plugin-inner-" + name
			handler, _, seatB := newNestedReceiptRig(t, "nested-receipt-plugin-"+name+"-", innerModel)
			host := &nestedCallPluginHost{handler: handler, model: innerModel, seatB: "nested-receipt-plugin-" + name + "-seat-b"}
			host.hasRouters = true
			host.route = func(_ context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
				if req.RequestedModel != outerModel {
					return pluginapi.ModelRouteResponse{}, false
				}
				return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: "nested-plugin"}, true
			}
			handler.SetModelRouterHost(host)

			e := gin.New()
			e.Use(logging.CPATraceIDMiddleware())
			e.POST("/v1/chat/completions", func(c *gin.Context) {
				ctx := context.WithValue(c.Request.Context(), "gin", c)
				raw := []byte(fmt.Sprintf(`{"model":%q}`, outerModel))
				if stream {
					data, _, errs := handler.ExecuteStreamWithAuthManager(ctx, "openai", outerModel, raw, "")
					var payload []byte
					if data != nil {
						for chunk := range data {
							payload = append(payload, chunk...)
						}
					}
					for errMsg := range errs {
						if errMsg != nil {
							c.JSON(http.StatusBadGateway, gin.H{"error": errMsg.Error.Error()})
							return
						}
					}
					c.Data(http.StatusOK, "text/event-stream", payload)
					return
				}
				body, _, errMsg := handler.ExecuteWithAuthManager(ctx, "openai", outerModel, raw, "")
				if errMsg != nil {
					c.JSON(http.StatusBadGateway, gin.H{"error": errMsg.Error.Error()})
					return
				}
				c.Data(http.StatusOK, "application/json", body)
			})
			resp := postNestedReceipt(t, e)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d", resp.StatusCode)
			}
			if !host.nested || host.nestedErr != "" {
				t.Fatalf("plugin nested call ran=%v err=%q", host.nested, host.nestedErr)
			}
			if got, route := resp.Header.Get(logging.CPAServedByHeader), resp.Header.Get(logging.CPARouteIDHeader); got != "" || route != "" {
				t.Fatalf("plugin answer carries wire identity from its nested call: served-by %q (seat B %q) route %q", got, seatB, route)
			}
		})
	}
}
