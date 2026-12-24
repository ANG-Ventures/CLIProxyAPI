package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type fusionRows struct {
	authID, barrier string
	rows            []usage.Record
	done            chan struct{}
}

func (p *fusionRows) HandleUsage(_ context.Context, record usage.Record) {
	switch record.AuthID {
	case p.authID:
		p.rows = append(p.rows, record)
	case p.barrier:
		close(p.done)
	}
}

// One Fusion turn is several upstream POSTs in one attempt context. Each POST has its own attempt
// id and row, and the context names the phase whose answer was delivered.
func TestCopilotFusionPhasesCarryTheirOwnAttemptID(t *testing.T) {
	const model = "gpt-5.4"
	const approve = `{\"assessment\":\"approve\",\"feedback\":\"good\"}`
	const revise = `{\"assessment\":\"revise\",\"feedback\":\"fix it\",\"defect\":{\"target\":\"answer\",\"evidence\":\"wrong\"}}`
	for _, tc := range []struct {
		name           string
		verdict        string
		revisionStatus int
		posts, served  int
	}{
		{"draft approved", approve, 0, 2, 0},
		{"revision delivered", revise, http.StatusOK, 3, 2},
		{"revision failed, draft kept", revise, http.StatusBadGateway, 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var meta copilot.AutoMetadata
			if err := json.Unmarshal([]byte(`{"tiers":[{"id":"hydrafusion-max","enabled":true}]}`), &meta); err != nil {
				t.Fatal(err)
			}
			auth := copilotTestAuth(t, "fusion-"+uuid.NewString(), model, copilot.Responses)
			auth.CopilotCatalog = auth.CopilotCatalog.WithAuto(meta)
			plan, err := json.Marshal(map[string]any{
				"fusion_mode": "hydrafusion-max", "fusion_pattern": "critique", "plan_version": "2",
				"session": map[string]any{"token": "fake-session-0123456789", "expires_at": time.Now().Add(time.Hour).Unix()},
				"steps":   []map[string]string{{"role": "draft", "model_id": model}, {"role": "critic", "model_id": model}, {"role": "revision", "model_id": model}},
			})
			if err != nil {
				t.Fatal(err)
			}

			var ids []string
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
				status, body := http.StatusOK, string(plan)
				if r.URL.Path == copilot.Responses {
					ids = append(ids, usage.AttemptIDFromContext(r.Context()))
					text := "phase answer"
					if len(ids) == 2 {
						text = tc.verdict
					}
					body = fmt.Sprintf(`{"id":"resp_%d","object":"response","status":"completed","model":%q,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"%s"}]}],"usage":{"input_tokens":1,"output_tokens":%d,"total_tokens":%d}}`, len(ids), model, text, len(ids), len(ids)+1)
					if len(ids) == 3 {
						status = tc.revisionStatus
					}
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			}))
			ctx = usage.WithAttemptID(ctx, strings.ReplaceAll(uuid.NewString(), "-", ""))

			capture := &fusionRows{authID: auth.ID, barrier: "barrier-" + uuid.NewString(), done: make(chan struct{})}
			usage.RegisterPlugin(capture)
			req := cliproxyexecutor.Request{Model: copilot.FusionMaxModel, Payload: []byte(`{"input":[{"role":"user","content":"hello"}]}`)}
			opts := cliproxyexecutor.Options{SourceFormat: tr.FormatOpenAIResponse, Headers: http.Header{"X-Session-Id": {uuid.NewString()}}}
			if _, err = NewCopilotExecutor(&config.Config{}).Execute(ctx, auth, req, opts); err != nil {
				t.Fatal(err)
			}
			usage.PublishRecord(context.Background(), usage.Record{AuthID: capture.barrier})
			select {
			case <-capture.done:
			case <-time.After(10 * time.Second):
				t.Fatal("usage barrier never arrived")
			}

			if len(ids) != tc.posts || len(capture.rows) != tc.posts {
				t.Fatalf("POSTs = %d, rows = %d, want %d of each", len(ids), len(capture.rows), tc.posts)
			}
			rowTokens := map[string]int64{}
			for _, row := range capture.rows {
				rowTokens[row.AttemptID] = row.Detail.OutputTokens
			}
			for i, id := range ids {
				tokens, ok := rowTokens[id]
				if !ok || len(rowTokens) != tc.posts {
					t.Fatalf("POST attempt ids %v do not map one to one onto rows %v", ids, rowTokens)
				}
				if want := int64(i + 1); tokens != want && !(i == 2 && tc.revisionStatus != http.StatusOK) {
					t.Fatalf("attempt %s row has %d output tokens, want %d", id, tokens, want)
				}
			}
			if got := usage.AttemptIDFromContext(ctx); got != ids[tc.served] {
				t.Fatalf("served attempt = %s, want POST %d of %v", got, tc.served+1, ids)
			}
		})
	}
}
