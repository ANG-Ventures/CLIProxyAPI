package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	authpkg "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
	"gopkg.in/yaml.v3"
)

// toolNamesAndKeys lists, as raw JSON tokens in wire order, every tool name and
// every key of every "properties" object in a tools array.
func toolNamesAndKeys(tools gjson.Result) (out []string) {
	var walk func(gjson.Result)
	walk = func(v gjson.Result) {
		if !v.IsObject() && !v.IsArray() {
			return
		}
		v.ForEach(func(k, child gjson.Result) bool {
			if k.String() == "properties" {
				child.ForEach(func(key, _ gjson.Result) bool { out = append(out, "key "+key.Raw); return true })
			}
			walk(child)
			return true
		})
	}
	for _, tool := range tools.Array() {
		out = append(out, "tool "+tool.Get("name").Raw)
		walk(tool.Get("input_schema"))
	}
	return out
}

// TestDPXRawToolNamesMatchBTPR is the btpr parity proof (t_d95416af).
// testdata/btpr-tui-2.1.290.json is the request body the claude-bpx TUI bridge
// (55883ac1) with Claude Code 2.1.290 sends upstream on btpr, recorded on
// loopback with no credential. The same body goes through this executor as a
// dtlx request: with the lane listed in raw-tool-names, tool names and property
// keys leave CPA as the recorded bytes; without it, or for another lane, none do.
func TestDPXRawToolNamesMatchBTPR(t *testing.T) {
	recorded, err := os.ReadFile(filepath.Join("testdata", "btpr-tui-2.1.290.json"))
	if err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T, rawLanes string) (wire []byte, client string) {
		t.Helper()
		e, req, opts := aliasFixture(t)
		var parsed config.Config
		if err := yaml.Unmarshal([]byte("dpx-content-alias:\n  raw-tool-names: "+rawLanes+"\n"), &parsed); err != nil {
			t.Fatal(err)
		}
		e.cfg.DPXContentAlias.Lanes = []string{"dtlx", "dslx"}
		e.cfg.DPXContentAlias.RawToolNames = parsed.DPXContentAlias.RawToolNames
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			wire, _ = io.ReadAll(r.Body)
			tool := gjson.GetBytes(wire, `tools.0`)
			key := ""
			tool.Get("input_schema.properties").ForEach(func(k, _ gjson.Result) bool { key = k.String(); return false })
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(aliasSSE(tool.Get("name").String(), key, "claude-sonnet-5-6"))
		}))
		defer upstream.Close()
		req.Model, req.Payload, opts.OriginalRequest = "claude-sonnet-5-6", recorded, recorded
		opts.Stream = true
		opts.Headers.Set("User-Agent", "claude-cli/2.1.290 (external, cli)")
		auth := &authpkg.Auth{ID: "parity", Provider: "claude", Attributes: map[string]string{"api_key": "offline-synthetic", "base_url": upstream.URL}}
		response, err := e.ExecuteStream(context.Background(), auth, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		for chunk := range response.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
			out.Write(chunk.Payload)
		}
		return wire, out.String()
	}

	want := toolNamesAndKeys(gjson.GetBytes(recorded, "tools"))
	if len(want) != 12 || want[0] != `tool "mcp__bpx__echo_probe"` {
		t.Fatalf("fixture changed: %q", want)
	}
	const call, input = `"name":"mcp__bpx__echo_probe"`, `{\"value\":\"/tmp/Hermes\"}`

	wire, client := run(t, "[dtlx]")
	t.Logf("btpr tools: %s", gjson.GetBytes(recorded, "tools").Raw)
	t.Logf("dtlr tools: %s", gjson.GetBytes(wire, "tools").Raw)
	if got := toolNamesAndKeys(gjson.GetBytes(wire, "tools")); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("names differ from btpr:\n got %q\nwant %q", got, want)
	}
	if got, echo := gjson.GetBytes(wire, "tools.0").Raw, gjson.GetBytes(recorded, "tools.0").Raw; got != echo {
		t.Errorf("echo_probe tool differs from btpr:\n got %s\nwant %s", got, echo)
	}
	if bytes.Contains(bytes.ToLower(wire), []byte("hermes")) {
		t.Errorf("component word left in prose: %s", wire)
	}
	if !strings.Contains(client, call) || !strings.Contains(client, input) {
		t.Errorf("tool_use not restored: %s", client)
	}

	for _, lanes := range []string{"[]", "[dslx]"} {
		wire, client := run(t, lanes)
		for _, token := range toolNamesAndKeys(gjson.GetBytes(wire, "tools")) {
			if !strings.Contains(token, `"dpx_v1_`) {
				t.Errorf("raw-tool-names %s: unaliased %s", lanes, token)
			}
		}
		if !strings.Contains(client, call) || !strings.Contains(client, input) {
			t.Errorf("raw-tool-names %s: tool_use not restored: %s", lanes, client)
		}
	}
}
