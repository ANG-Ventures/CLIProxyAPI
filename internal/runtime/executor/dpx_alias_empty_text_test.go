package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// dpxEmptyTextTurn carries a zero-length text block, which
// stripEmptyAnthropicTextBlocksDoc deletes on the api.anthropic.com route.
const dpxEmptyTextTurn = `[{"role":"user","content":[{"type":"text","text":"Read sandbox"},{"type":"text","text":""}]}]`

// The strip is a business-body edit, so it must run BEFORE prepareDPXAlias. Moved
// after it, the DPX byte guard refuses the turn with contentalias:post_alias_mutation
// (order set by the v8.1.35 merge t_e7060630, pinned by t_7e5f0db4).
func TestDPXAliasEmptyTextBlockServedExecute(t *testing.T) {
	runDPXEmptyTextTurn(t, false)
}

func TestDPXAliasEmptyTextBlockServedStream(t *testing.T) {
	runDPXEmptyTextTurn(t, true)
}

func runDPXEmptyTextTurn(t *testing.T, stream bool) {
	t.Helper()
	e, req, opts := aliasFixture(t)
	payload := strings.Replace(string(req.Payload), `"system":"Hermes"`, `"system":[{"type":"text","text":`+dpxJSON(t, dpxStockBlockNoCC)+`},{"type":"text","text":"Hermes"}]`, 1)
	payload = strings.Replace(payload, `"messages":`+dpxTurnOne, `"messages":`+dpxEmptyTextTurn, 1)
	if stream {
		payload = `{"stream":true,` + payload[1:]
		opts.Stream = true
	}
	if got := gjson.Get(payload, "messages.0.content.#").Int(); got != 2 {
		t.Fatalf("fixture carries %d content blocks, want 2", got)
	}
	req.Payload = []byte(payload)
	opts.OriginalRequest = req.Payload

	// The strip only runs for the Anthropic base URL, so the upstream is an
	// in-memory round tripper instead of a loopback server.
	calls := 0
	var body []byte
	transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.anthropic.com" {
			return nil, fmt.Errorf("unexpected destination %s", r.URL.Host)
		}
		calls++
		var errRead error
		if body, errRead = io.ReadAll(r.Body); errRead != nil {
			return nil, errRead
		}
		name, key := gjson.GetBytes(body, "tools.0.name").String(), ""
		gjson.GetBytes(body, "tools.0.input_schema.properties").ForEach(func(k, _ gjson.Result) bool { key = k.String(); return false })
		contentType := "application/json"
		reply := []byte(fmt.Sprintf(`{"id":"m","type":"message","role":"assistant","model":%q,"content":[{"type":"tool_use","id":"c","name":%q,"input":{%q:"/tmp/Hermes"}}],"stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":7}}`, req.Model, name, key))
		if stream {
			contentType, reply = "text/event-stream", aliasSSE(name, key, req.Model)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(bytes.NewReader(reply)), Request: r}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := offlineAuth("https://api.anthropic.com")

	var response []byte
	if stream {
		result, err := e.ExecuteStream(ctx, auth, req, opts)
		if err != nil {
			t.Fatalf("aliased turn with an empty text block refused: %v (calls=%d)", err, calls)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
			response = append(response, chunk.Payload...)
		}
	} else {
		result, err := e.Execute(ctx, auth, req, opts)
		if err != nil {
			t.Fatalf("aliased turn with an empty text block refused: %v (calls=%d)", err, calls)
		}
		response = result.Payload
	}
	if calls != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls)
	}
	if !strings.HasPrefix(gjson.GetBytes(body, "tools.0.name").String(), "dpx_v1_t_") || bytes.Contains(body, []byte("Hermes")) {
		t.Fatalf("upstream body not aliased: %s", body)
	}
	content := gjson.GetBytes(body, "messages.0.content")
	if content.Get("#").Int() != 1 || content.Get("0.text").String() != "Read sandbox" {
		t.Fatalf("empty text block not stripped: %s", content.Raw)
	}
	if !bytes.Contains(response, []byte("Read")) || !bytes.Contains(response, []byte("/tmp/Hermes")) {
		t.Fatalf("response not restored: %s", response)
	}
}
