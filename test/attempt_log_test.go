package test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	openaihandlers "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

type attemptLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *attemptLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *attemptLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestAttemptLogLines drives /v1/responses through the real middleware, handler, conductor and Codex executor and reads
// the lines the application log holds afterwards.
func TestAttemptLogLines(t *testing.T) {
	const (
		model   = "gpt-5.4"
		created = `{"type":"response.created","response":{"id":"r1","model":"gpt-5.4-served"}}`
		delta   = `{"type":"response.output_text.delta","item_id":"m1","output_index":0,"delta":"hi"}`
		done    = `{"type":"response.completed","response":{"id":"r1","model":"gpt-5.4-served","status":"completed","output":[],"usage":{"input_tokens":18000,"input_tokens_details":{"cached_tokens":14000},"output_tokens":100,"output_tokens_details":{"reasoning_tokens":40},"total_tokens":18100}}}`
		noUsage = `{"type":"response.completed","response":{"id":"r1","model":"gpt-5.4-served","status":"completed","output":[]}}`
		keyHigh = "attempt-log-key-high"
		keyLow  = "attempt-log-key-low"
	)
	counts := map[string]any{"input": 18000.0, "cached": 14000.0, "output": 100.0, "total": 18100.0}
	type want struct {
		status int
		served any
		usage  any
	}
	for _, tc := range []struct {
		name      string
		off       bool
		stream    bool
		events    []string
		hang      bool // upstream stays open after its events; the caller hangs up
		highFails bool // the first login answers 429
		want      []want
	}{
		{name: "streamed", stream: true, events: []string{created, delta, done}, want: []want{{200, "gpt-5.4-served", counts}}},
		{name: "not streamed", events: []string{created, delta, done}, want: []want{{200, "gpt-5.4-served", counts}}},
		{name: "cut by the upstream", stream: true, events: []string{created, delta}, want: []want{{408, "gpt-5.4-served", nil}}},
		{name: "cut by the caller", stream: true, events: []string{created, delta}, hang: true, want: []want{{499, "gpt-5.4-served", nil}}},
		{name: "ended without usage", stream: true, events: []string{created, delta, noUsage}, want: []want{{200, "gpt-5.4-served", nil}}},
		{name: "second login after a 429", stream: true, events: []string{created, delta, done}, highFails: true,
			want: []want{{429, nil, nil}, {200, "gpt-5.4-served", counts}}},
		{name: "switched off", off: true, stream: true, events: []string{created, delta, done}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.highFails && r.Header.Get("Authorization") == "Bearer "+keyHigh {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, `{"error":{"type":"usage_limit_reached","message":"limit","resets_in_seconds":3600}}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				for _, event := range tc.events {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
				}
				w.(http.Flusher).Flush()
				if tc.hang {
					<-r.Context().Done()
				}
			}))
			defer upstream.Close()

			manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
			manager.SetRetryConfig(0, 0, 0)
			cfg := &config.Config{}
			manager.RegisterExecutor(runtimeexecutor.NewCodexExecutor(cfg))
			for i, key := range []string{keyHigh, keyLow} {
				id := "attempt-log-" + strings.ReplaceAll(tc.name, " ", "-") + fmt.Sprint(i)
				registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
				if _, err := manager.Register(context.Background(), &cliproxyauth.Auth{
					ID: id, Provider: "codex", Status: cliproxyauth.StatusActive, Label: "someone@example.com",
					Attributes: map[string]string{"base_url": upstream.URL, "api_key": key, "priority": fmt.Sprint(2 - i)},
				}); err != nil {
					t.Fatal(err)
				}
			}

			logging.SetAttemptLogEnabled(!tc.off)
			t.Cleanup(func() { logging.SetAttemptLogEnabled(false) })
			captured := &attemptLogBuffer{}
			logger := log.StandardLogger()
			previousOut, previousFormatter := logger.Out, logger.Formatter
			log.SetOutput(captured)
			log.SetFormatter(&logging.LogFormatter{})
			t.Cleanup(func() { log.SetOutput(previousOut); log.SetFormatter(previousFormatter) })

			gin.SetMode(gin.TestMode)
			engine := gin.New()
			engine.Use(logging.GinLogrusLogger())
			engine.POST("/v1/responses", openaihandlers.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)).Responses)
			front := httptest.NewServer(engine)
			defer front.Close()

			ctx, hangUp := context.WithCancel(context.Background())
			defer hangUp()
			request, _ := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+"/v1/responses",
				strings.NewReader(fmt.Sprintf(`{"model":%q,"input":[{"role":"user","content":"secret words"}],"stream":%t}`, model, tc.stream)))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer caller-key")
			request.Header.Set("session-id", "Run-7_ABC")
			request.Header.Set("x-hermes-session", "hermes-sess:fb-1")
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			if tc.hang {
				if _, err = bufio.NewReader(response.Body).ReadString('\n'); err != nil {
					t.Fatal(err)
				}
				hangUp()
			}
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()

			// The access line is the last thing a request logs before its open attempts are closed.
			var lines []string
			deadline := time.Now().Add(5 * time.Second)
			for {
				lines = nil
				for _, line := range strings.Split(captured.String(), "\n") {
					if strings.Contains(line, logging.AttemptLogEvent) {
						lines = append(lines, line)
					}
				}
				if strings.Contains(captured.String(), `"/v1/responses"`) && len(lines) >= len(tc.want) || time.Now().After(deadline) {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if len(lines) != len(tc.want) {
				t.Fatalf("%d attempt lines, want %d:\n%s", len(lines), len(tc.want), captured.String())
			}
			for i, line := range lines {
				var got map[string]any
				if err := json.Unmarshal([]byte(line), &got); err != nil {
					t.Fatalf("not one JSON object: %v: %s", err, line)
				}
				if _, err := time.Parse(time.RFC3339, fmt.Sprint(got["ts"])); err != nil || got["request_id"] == "" {
					t.Errorf("ts or request_id missing: %s", line)
				}
				delete(got, "ts")
				delete(got, "request_id")
				expected := map[string]any{
					"event": "upstream_attempt", "path": "/v1/responses", "status": float64(tc.want[i].status), "stream": tc.stream,
					"asked_model": model, "served_model": tc.want[i].served, "usage": tc.want[i].usage,
					"session": map[string]any{"session-id": "Run-7_ABC", "x-hermes-session": "hermes-sess:fb-1"},
				}
				if !reflect.DeepEqual(got, expected) {
					t.Errorf("line %d\n got %v\nwant %v", i, got, expected)
				}
				for _, secret := range []string{keyHigh, keyLow, "caller-key", "someone@example.com", "secret words"} {
					if strings.Contains(line, secret) {
						t.Errorf("line holds %q: %s", secret, line)
					}
				}
				t.Log(line)
			}
		})
	}
}

func TestAttemptLogConfig(t *testing.T) {
	for text, want := range map[string]bool{
		"debug: false\n":                         false,
		"attempt-log: true\n":                    true,
		"config-version: 8\nattempt-log: true\n": true,
		"config-version: 8\nobservability:\n  logs:\n    attempt-log: true\n": true,
	} {
		cfg, err := config.ParseConfigBytes([]byte(text))
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}
		if cfg.AttemptLog != want {
			t.Errorf("%q: attempt-log = %t, want %t", text, cfg.AttemptLog, want)
		}
	}
}
