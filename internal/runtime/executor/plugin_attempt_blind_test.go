package executor_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// attemptIDPattern is the shape of an attempt ID anywhere in a dump of what a plugin was given.
var attemptIDPattern = regexp.MustCompile(`(^|[^0-9a-f])[0-9a-f]{32}([^0-9a-f]|$)`)

// pluginSight records everything the host hands to a plugin and what of it names an attempt.
type pluginSight struct {
	mu     sync.Mutex
	calls  map[string]int
	keys   map[string]bool // metadata and context keys, to show the recorder sees them
	leaked map[string]bool
}

func newPluginSight() *pluginSight {
	return &pluginSight{calls: map[string]int{}, keys: map[string]bool{}, leaked: map[string]bool{}}
}

// look records one key and value. A receipt is recognised by what it can do, not by its name.
func (s *pluginSight) look(where string, value any) {
	s.keys[where] = true
	_, receipt := value.(interface {
		Served(authIndex, attemptID string)
	})
	if receipt || strings.Contains(where, "attempt_receipt") {
		s.leaked[where+" is an attempt receipt"] = true
	}
	if raw, ok := value.([]byte); ok {
		value = string(raw)
	}
	if found := attemptIDPattern.FindString(fmt.Sprintf("%+v", value)); found != "" {
		s.leaked[where+" has attempt id "+found] = true
	}
}

func (s *pluginSight) metadata(call string, meta map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[call]++
	for key, value := range meta {
		s.look(call+" metadata "+key, value)
	}
}

func (s *pluginSight) request(call string, ctx context.Context, req pluginapi.ExecutorRequest) {
	s.metadata(call, req.Metadata)
	s.mu.Lock()
	defer s.mu.Unlock()
	fields := reflect.ValueOf(req)
	for i := range fields.NumField() {
		if name := fields.Type().Field(i).Name; name != "HTTPClient" && name != "Metadata" {
			s.look(call+" request field "+name, fields.Field(i).Interface())
		}
	}
	for _, key := range contextKeys(ctx) {
		value := ctx.Value(key)
		ginCtx, ok := value.(*gin.Context)
		if !ok {
			s.look(fmt.Sprintf("%s context %T(%v)", call, key, key), value)
			continue
		}
		for ginKey, ginValue := range ginCtx.Keys {
			s.look(fmt.Sprintf("%s context gin key %v", call, ginKey), ginValue)
		}
	}
	if cliproxyexecutor.AttemptReceiptFromContext(ctx) != nil || cliproxyexecutor.AttemptIDFromContext(ctx) != "" {
		s.leaked[call+" context answers the attempt accessors"] = true
	}
}

// contextKeys lists the key of every value in the chain of ctx, exported or not.
func contextKeys(ctx context.Context) []any {
	var keys []any
	var walk func(v reflect.Value)
	walk = func(v reflect.Value) {
		for v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return
			}
			v = v.Elem()
		}
		if v.Kind() != reflect.Struct {
			return
		}
		if !v.CanAddr() {
			addressable := reflect.New(v.Type()).Elem()
			addressable.Set(v)
			v = addressable
		}
		contextType := reflect.TypeFor[context.Context]()
		for i := range v.NumField() {
			field := v.Field(i)
			field = reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
			switch {
			case v.Type().Field(i).Name == "key" && field.Kind() == reflect.Interface && !field.IsNil():
				keys = append(keys, field.Interface())
			case field.Type() == contextType, field.Kind() == reflect.Struct && v.Type().Field(i).Anonymous,
				field.Kind() == reflect.Pointer && field.Type().Implements(contextType):
				walk(field)
			}
		}
	}
	walk(reflect.ValueOf(&ctx))
	return keys
}

func (s *pluginSight) check(t *testing.T, call string, calls int) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls[call] != calls {
		t.Fatalf("%s calls = %d, want %d (all: %v)", call, s.calls[call], calls, s.calls)
	}
	for _, key := range []string{call + " metadata requested_model", call + " request field Payload", call + " context gin key __cpa_trace_state__"} {
		if !s.keys[key] {
			t.Errorf("the recorder did not see %q, so it proves nothing: %v", key, s.keys)
		}
	}
	for leak := range s.leaked {
		t.Errorf("a plugin saw: %s", leak)
	}
}

// watchedHooks records the metadata the other plugin kinds of a model call are given.
type watchedHooks struct {
	*pluginSight
	target string // executor plugin that serves rowsPluginModel; empty leaves routing alone
}

func (h watchedHooks) RouteModel(_ context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, error) {
	h.metadata("router", req.Metadata)
	if h.target == "" || req.RequestedModel != rowsPluginModel {
		return pluginapi.ModelRouteResponse{}, nil
	}
	return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: h.target}, nil
}

func (h watchedHooks) InterceptRequestBeforeAuth(_ context.Context, req pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	h.metadata("before-auth interceptor", req.Metadata)
	return pluginapi.RequestInterceptResponse{}, nil
}

func (h watchedHooks) InterceptRequestAfterAuth(_ context.Context, req pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	h.metadata("after-auth interceptor", req.Metadata)
	return pluginapi.RequestInterceptResponse{}, nil
}

func (h watchedHooks) InterceptResponse(_ context.Context, req pluginapi.ResponseInterceptRequest) (pluginapi.ResponseInterceptResponse, error) {
	h.metadata("response interceptor", req.Metadata)
	return pluginapi.ResponseInterceptResponse{}, nil
}

func (h watchedHooks) InterceptStreamChunk(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
	h.metadata("stream interceptor", req.Metadata)
	return pluginapi.StreamChunkInterceptResponse{}, nil
}

func (h watchedHooks) Pick(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
	h.metadata("scheduler", req.Options.Metadata)
	return pluginapi.SchedulerPickResponse{}, nil
}

func (h watchedHooks) install(rig *rowsRig, host *pluginhost.Host) {
	host.RegisterPluginForTest("rows-hooks", pluginapi.Plugin{Metadata: pluginapi.Metadata{Name: "rows-hooks"}, Capabilities: pluginapi.Capabilities{
		ModelRouter: h, RequestInterceptor: h, ResponseInterceptor: h, StreamChunkInterceptor: h, Scheduler: h,
	}})
	rig.base.SetPluginHost(host)
	rig.base.SetModelRouterHost(host)
	rig.base.AuthManager.SetPluginScheduler(host)
}

// nestedCall makes a model call for rowsPluginModel from inside another execution.
func nestedCall(t *testing.T, base *handlers.BaseAPIHandler, ctx context.Context, stream bool) {
	req := handlers.ModelExecutionRequest{
		EntryProtocol: "openai-response", ExitProtocol: "openai-response", Model: rowsPluginModel, Stream: stream,
		Body: fmt.Appendf(nil, `{"model":%q,"stream":%t,"input":"nested"}`, rowsPluginModel, stream),
	}
	if !stream {
		if _, errMsg := base.ExecuteModel(ctx, req); errMsg != nil {
			t.Errorf("nested call: %v", errMsg.Error)
		}
		return
	}
	result, errMsg := base.ExecuteModelStream(ctx, req)
	if errMsg != nil {
		t.Errorf("nested call: %v", errMsg.Error)
		return
	}
	for range result.Chunks {
	}
}

// The attempt receipt and the attempt ID exist for two response headers. An executor plugin that
// could see either could answer or bill differently because of it, so none may see them: not in
// the metadata, not in a request field, and not in a context value.
func TestExecutorPluginNeverSeesTheAttempt(t *testing.T) {
	for _, operation := range []string{"nonstream", "stream", "count"} {
		stream := operation == "stream"
		run := func(t *testing.T, rig *rowsRig, model string) http.Header {
			t.Helper()
			if operation != "count" {
				return rig.answer(model, stream, http.StatusOK)
			}
			rig.engine.(*gin.Engine).POST("/count", func(c *gin.Context) {
				body, _ := io.ReadAll(c.Request.Body)
				ctx := context.WithValue(c.Request.Context(), "gin", c)
				if _, _, errMsg := rig.base.ExecuteCountWithAuthManager(ctx, "openai-response", model, body, ""); errMsg != nil {
					t.Errorf("count: %v", errMsg.Error)
				}
			})
			return rig.answerAt("/count", model, false, http.StatusOK)
		}

		t.Run("Home-routed/"+operation, func(t *testing.T) {
			rig, sight := newRowsRig(t, &config.Config{}, served()), newPluginSight()
			plugin := &rowsReceiptPlugin{observe: func(ctx context.Context, req pluginapi.ExecutorRequest) {
				sight.request("executor", ctx, req)
			}}
			watchedHooks{pluginSight: sight}.install(rig, rig.routeThroughHome(plugin.capabilities()))
			run(t, rig, rowsPluginModel)
			sight.check(t, "executor", 1)
			for _, hook := range []string{"router", "before-auth interceptor", "after-auth interceptor"} {
				if sight.calls[hook] == 0 {
					t.Errorf("%s was never called: %v", hook, sight.calls)
				}
			}
		})

		t.Run("direct dispatch/"+operation, func(t *testing.T) {
			rig, sight := newRowsRig(t, &config.Config{}, served()), newPluginSight()
			directPlugin(rig, sight)
			run(t, rig, rowsPluginModel)
			sight.check(t, "executor", 1)
		})

		if operation == "count" {
			continue // a plugin cannot make a nested count call
		}

		t.Run("nested call from a Home-routed plugin/"+operation, func(t *testing.T) {
			rig, sight := newRowsRig(t, &config.Config{}, served()), newPluginSight()
			nested := false
			plugin := &rowsReceiptPlugin{observe: func(ctx context.Context, req pluginapi.ExecutorRequest) {
				sight.request("executor", ctx, req)
				if !nested {
					nested = true
					nestedCall(t, rig.base, ctx, stream)
				}
			}}
			rig.routeThroughHome(plugin.capabilities())
			run(t, rig, rowsPluginModel)
			sight.check(t, "executor", 2)
		})

		// Seat A's own upstream attempt is open while the nested call goes straight to the plugin.
		t.Run("nested call from a built-in executor/"+operation, func(t *testing.T) {
			rig, sight := newRowsRig(t, &config.Config{}, served(rowsCreated, rowsDelta, rowsCompleted)), newPluginSight()
			directPlugin(rig, sight)
			rig.exec.nested = func(ctx context.Context, stream bool) {
				if cliproxyexecutor.AttemptReceiptFromContext(ctx) == nil || cliproxyexecutor.AttemptIDFromContext(ctx) == "" {
					t.Error("the outer execution has no attempt, so the nested call proves nothing")
				}
				nestedCall(t, rig.base, ctx, stream)
			}
			run(t, rig, rowsModel)
			sight.check(t, "executor", 1)
			if sight.calls["scheduler"] == 0 {
				t.Errorf("scheduler was never called: %v", sight.calls)
			}
		})
	}
}

// directPlugin installs an executor plugin that a router plugin sends rowsPluginModel to.
func directPlugin(rig *rowsRig, sight *pluginSight) {
	plugin := &rowsReceiptPlugin{observe: func(ctx context.Context, req pluginapi.ExecutorRequest) {
		sight.request("executor", ctx, req)
	}}
	capabilities := plugin.capabilities()
	capabilities.ExecutorModelScope = pluginapi.ExecutorModelScopeBoth
	host := pluginhost.New()
	host.RegisterPluginForTest("rows-plugin", pluginapi.Plugin{Metadata: pluginapi.Metadata{Name: "rows-plugin"}, Capabilities: capabilities})
	watchedHooks{pluginSight: sight, target: "rows-plugin"}.install(rig, host)
}

// Hiding the attempt from the plugin must not hide the plugin's upstream request from the headers.
func TestHomeRoutedPluginStreamStillNamesItsAttempt(t *testing.T) {
	posts := 0
	rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
		posts++
		return jsonReply(req, http.StatusOK, `{}`), nil
	})
	plugin := &rowsReceiptPlugin{observe: func(ctx context.Context, req pluginapi.ExecutorRequest) {
		if _, err := req.HTTPClient.Do(ctx, pluginapi.HTTPRequest{Method: http.MethodPost, URL: "http://upstream.invalid/", Body: []byte("{}")}); err != nil {
			t.Error(err)
		}
	}}
	rig.routeThroughHome(plugin.capabilities())
	header := rig.answer(rowsPluginModel, true, http.StatusOK)
	servedBy, routeID := header.Get("x-pool-served-by"), header.Get("x-pool-route-id")
	if posts != 1 || len(servedBy) == 0 || !attemptIDPattern.MatchString(routeID) {
		t.Fatalf("posts = %d, served-by %q, route id %q", posts, servedBy, routeID)
	}
}
