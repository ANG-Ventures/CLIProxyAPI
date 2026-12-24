package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type receiptFailingPluginHost struct {
	handlerDirectExecutorRouteHost
	sawReceipt bool
	called     bool
}

func carriesReceipt(ctx context.Context, meta map[string]any) bool {
	for _, value := range meta {
		if _, ok := value.(coreexecutor.AttemptReceipt); ok {
			return true
		}
	}
	return coreexecutor.AttemptReceiptFromContext(ctx) != nil || coreexecutor.AttemptIDFromContext(ctx) != ""
}

func (h *receiptFailingPluginHost) ExecutePluginExecutor(ctx context.Context, pluginID string, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	h.called = true
	h.sawReceipt = carriesReceipt(ctx, opts.Metadata)
	return coreexecutor.Response{}, errors.New("plugin upstream failed")
}

func (h *receiptFailingPluginHost) ExecutePluginExecutorStream(ctx context.Context, pluginID string, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	h.called = true
	h.sawReceipt = carriesReceipt(ctx, opts.Metadata)
	return nil, errors.New("plugin upstream failed")
}

// A direct executor-plugin dispatch never enters the conductor, so a failed answer must carry
// no wire identity at all: not served-by none (which claims no model attempt was made).
func TestWireIdentityPluginDispatchCarriesNoReceipt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "nonstream", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			model := "plugin-receipt-model-" + name
			host := &receiptFailingPluginHost{}
			host.hasRouters = true
			host.route = func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
				return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: "receipt-plugin"}, true
			}
			handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
			handler.SetModelRouterHost(host)

			e := gin.New()
			e.Use(logging.CPATraceIDMiddleware())
			e.POST("/v1/responses", func(c *gin.Context) {
				ctx := context.WithValue(c.Request.Context(), "gin", c)
				raw := []byte(fmt.Sprintf(`{"model":%q}`, model))
				if stream {
					data, _, errs := handler.ExecuteStreamWithAuthManager(ctx, "openai-response", model, raw, "")
					if data != nil {
						for range data {
						}
					}
					for errMsg := range errs { // closed by the handler
						if errMsg != nil {
							c.JSON(http.StatusBadGateway, gin.H{"error": errMsg.Error.Error()})
							return
						}
					}
					c.Status(http.StatusOK)
					return
				}
				_, _, errMsg := handler.ExecuteWithAuthManager(ctx, "openai-response", model, raw, "")
				if errMsg == nil {
					t.Error("plugin failure not surfaced")
					c.Status(http.StatusOK)
					return
				}
				c.JSON(http.StatusBadGateway, gin.H{"error": errMsg.Error.Error()})
			})
			srv := httptest.NewServer(e)
			defer srv.Close()
			resp, err := http.Post(srv.URL+"/v1/responses", "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode < 400 {
				t.Fatalf("status %d, want failure", resp.StatusCode)
			}
			if !host.called {
				t.Fatal("plugin executor never dispatched")
			}
			if host.sawReceipt {
				t.Fatal("plugin dispatch carried the attempt receipt")
			}
			if got, route := resp.Header.Get(logging.CPAServedByHeader), resp.Header.Get(logging.CPARouteIDHeader); got != "" || route != "" {
				t.Fatalf("plugin dispatch reported wire identity: served-by %q route %q", got, route)
			}
		})
	}
}
