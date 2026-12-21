package chat_completions

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
)

// Fleet opt-in X-CPA-Codex-Commentary: content (t_16c00743). A voice caller
// (Echo calls) speaks the model's pre-tool sentence; since 93ee0b48 that
// phase=commentary text went to reasoning_content and was never spoken.

func commentaryContentCtx(optIn bool) context.Context {
	if optIn {
		return translatorcommon.WithCodexChatCommentaryAsContent(context.Background(), true)
	}
	return context.Background()
}

func collectCommentaryStream(ctx context.Context, chunks [][]byte) (content, reasoning string, toolNames []string) {
	var param any
	var contentSB, reasoningSB strings.Builder
	for _, chunk := range chunks {
		for _, out := range ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, chunk, &param) {
			if v := ojson.GetBytesNoCopy(out, "choices.0.delta.content"); v.Exists() {
				contentSB.WriteString(v.String())
			}
			if v := ojson.GetBytesNoCopy(out, "choices.0.delta.reasoning_content"); v.Exists() {
				reasoningSB.WriteString(v.String())
			}
			for _, tc := range ojson.GetBytesNoCopy(out, "choices.0.delta.tool_calls").Array() {
				if name := tc.Get("function.name").String(); name != "" {
					toolNames = append(toolNames, name)
				}
			}
		}
	}
	return contentSB.String(), reasoningSB.String(), toolNames
}

// The Echo shape: a commentary introduction, then request_transfer.
var echoTransferStream = [][]byte{
	[]byte(`data: {"type":"response.created","response":{"id":"resp_echo","model":"gpt-5.4"}}`),
	[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_c","type":"message","role":"assistant","phase":"commentary","content":[]}}`),
	[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_c","delta":"Hi, I'm an assistant calling for "}`),
	[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_c","delta":"Alex Gierczyk."}`),
	[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_c","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Hi, I'm an assistant calling for Alex Gierczyk."}]}}`),
	[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"request_transfer","arguments":""}}`),
	[]byte(`data: {"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_1","delta":"{}"}`),
	[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"request_transfer","arguments":"{}"}}`),
	[]byte(`data: {"type":"response.completed","response":{"id":"resp_echo","status":"completed"}}`),
}

const echoIntro = "Hi, I'm an assistant calling for Alex Gierczyk."

func TestCommentaryContentOptIn_StreamBeforeTool(t *testing.T) {
	t.Run("with_header_commentary_is_content", func(t *testing.T) {
		content, reasoning, tools := collectCommentaryStream(commentaryContentCtx(true), echoTransferStream)
		if content != echoIntro {
			t.Fatalf("content = %q, want %q", content, echoIntro)
		}
		if reasoning != "" {
			t.Fatalf("reasoning_content = %q, want empty", reasoning)
		}
		if len(tools) != 1 || tools[0] != "request_transfer" {
			t.Fatalf("tool calls = %v, want [request_transfer]", tools)
		}
	})
	t.Run("without_header_upstream_unchanged", func(t *testing.T) {
		content, reasoning, tools := collectCommentaryStream(commentaryContentCtx(false), echoTransferStream)
		if content != "" {
			t.Fatalf("content = %q, want empty", content)
		}
		if reasoning != echoIntro {
			t.Fatalf("reasoning_content = %q, want %q", reasoning, echoIntro)
		}
		if len(tools) != 1 || tools[0] != "request_transfer" {
			t.Fatalf("tool calls = %v, want [request_transfer]", tools)
		}
	})
}

func TestCommentaryContentOptIn_StreamShapes(t *testing.T) {
	cases := []struct {
		name   string
		chunks [][]byte
	}{
		{"keyed_deltas", [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"r1","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","phase":"commentary","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"Checking now."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking now."}]}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","phase":"final_answer","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_2","delta":"Final answer."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Final answer."}]}}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"r1","status":"completed"}}`),
		}},
		{"unkeyed_deltas", [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"r2","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","item":{"type":"message","role":"assistant","phase":"commentary"}}`),
			[]byte(`data: {"type":"response.output_text.delta","delta":"Checking now."}`),
			[]byte(`data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking now."}]}}`),
			[]byte(`data: {"type":"response.output_item.added","item":{"type":"message","role":"assistant","phase":"final_answer"}}`),
			[]byte(`data: {"type":"response.output_text.delta","delta":"Final answer."}`),
			[]byte(`data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Final answer."}]}}`),
		}},
		{"done_only", [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"r3","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking now."}]}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Final answer."}]}}`),
		}},
		{"phase_only_in_completed_output", [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"r4","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"Checking now."}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_2","delta":"Final answer."}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"r4","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking now."}]},{"id":"msg_2","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Final answer."}]}]}}`),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/with_header", func(t *testing.T) {
			content, reasoning, _ := collectCommentaryStream(commentaryContentCtx(true), tc.chunks)
			if want := "Checking now.\n\nFinal answer."; content != want {
				t.Fatalf("content = %q, want %q", content, want)
			}
			if reasoning != "" {
				t.Fatalf("reasoning_content = %q, want empty", reasoning)
			}
		})
		t.Run(tc.name+"/without_header", func(t *testing.T) {
			content, reasoning, _ := collectCommentaryStream(commentaryContentCtx(false), tc.chunks)
			if content != "Final answer." {
				t.Fatalf("content = %q, want %q", content, "Final answer.")
			}
			if reasoning != "Checking now." {
				t.Fatalf("reasoning_content = %q, want %q", reasoning, "Checking now.")
			}
		})
	}
}

var echoTransferNonStream = []byte(`{"type":"response.completed","response":{"id":"resp_echo","object":"response","status":"completed","model":"gpt-5.4","output":[` +
	`{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Hi, I'm an assistant calling for Alex Gierczyk."}]},` +
	`{"type":"function_call","call_id":"call_1","name":"request_transfer","arguments":"{}"}` +
	`]}}`)

func TestCommentaryContentOptIn_NonStream(t *testing.T) {
	t.Run("with_header_commentary_is_content", func(t *testing.T) {
		out := ConvertCodexResponseToOpenAINonStream(commentaryContentCtx(true), "gpt-5.4", nil, nil, echoTransferNonStream, nil)
		if got := ojson.GetBytesNoCopy(out, "choices.0.message.content").String(); got != echoIntro {
			t.Fatalf("content = %q, want %q; payload=%s", got, echoIntro, out)
		}
		if v := ojson.GetBytesNoCopy(out, "choices.0.message.reasoning_content"); v.Type != ojson.Null {
			t.Fatalf("reasoning_content = %s, want null; payload=%s", v.Raw, out)
		}
		if got := ojson.GetBytesNoCopy(out, "choices.0.message.tool_calls.0.function.name").String(); got != "request_transfer" {
			t.Fatalf("tool = %q, want request_transfer; payload=%s", got, out)
		}
	})
	t.Run("without_header_upstream_unchanged", func(t *testing.T) {
		out := ConvertCodexResponseToOpenAINonStream(commentaryContentCtx(false), "gpt-5.4", nil, nil, echoTransferNonStream, nil)
		if v := ojson.GetBytesNoCopy(out, "choices.0.message.content"); v.Type != ojson.Null {
			t.Fatalf("content = %s, want null; payload=%s", v.Raw, out)
		}
		if got := ojson.GetBytesNoCopy(out, "choices.0.message.reasoning_content").String(); got != echoIntro {
			t.Fatalf("reasoning_content = %q, want %q; payload=%s", got, echoIntro, out)
		}
	})
}

// A reasoning summary is private: the opt-in moves commentary only.
func TestCommentaryContentOptIn_ReasoningSummaryNeverContent(t *testing.T) {
	const secret = "Private plan: do not say this."
	ctx := commentaryContentCtx(true)

	raw := []byte(`{"type":"response.completed","response":{"id":"r","model":"gpt-5.4","status":"completed","output":[` +
		`{"type":"reasoning","summary":[{"type":"summary_text","text":"` + secret + `"}],"content":[{"type":"reasoning_text","text":"` + secret + `"}]},` +
		`{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking files."}]},` +
		`{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"All green."}]}` +
		`]}}`)
	out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)
	content := ojson.GetBytesNoCopy(out, "choices.0.message.content").String()
	if strings.Contains(content, "Private plan") {
		t.Fatalf("nonstream content leaked reasoning: %q", content)
	}
	if want := "Checking files.\n\nAll green."; content != want {
		t.Fatalf("nonstream content = %q, want %q", content, want)
	}
	if got := ojson.GetBytesNoCopy(out, "choices.0.message.reasoning_content").String(); !strings.Contains(got, secret) || strings.Contains(got, "Checking files.") {
		t.Fatalf("nonstream reasoning_content = %q, want the summary only", got)
	}

	chunks := [][]byte{
		[]byte(`data: {"type":"response.created","response":{"id":"rs","model":"gpt-5.4"}}`),
		[]byte(`data: {"type":"response.reasoning_summary_text.delta","delta":"` + secret + `"}`),
		[]byte(`data: {"type":"response.reasoning_summary_text.done","text":"` + secret + `"}`),
		[]byte(`data: {"type":"response.reasoning_text.delta","delta":"` + secret + `"}`),
		[]byte(`data: {"type":"response.reasoning_text.done","text":"` + secret + `"}`),
		[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_c","type":"message","role":"assistant","phase":"commentary","content":[]}}`),
		[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_c","delta":"Checking files."}`),
		[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_c","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking files."}]}}`),
		[]byte(`data: {"type":"response.completed","response":{"id":"rs","status":"completed"}}`),
	}
	streamContent, streamReasoning, _ := collectCommentaryStream(ctx, chunks)
	if strings.Contains(streamContent, "Private plan") {
		t.Fatalf("stream content leaked reasoning: %q", streamContent)
	}
	if streamContent != "Checking files." {
		t.Fatalf("stream content = %q, want %q", streamContent, "Checking files.")
	}
	if !strings.Contains(streamReasoning, secret) || strings.Contains(streamReasoning, "Checking files.") {
		t.Fatalf("stream reasoning_content = %q, want the reasoning only", streamReasoning)
	}
}

// Finding 40997af6012f: an unkeyed commentary item followed by a keyed
// final_answer done for a different item. Matching must use the item's own
// phase, so the opt-in never attaches the answer to the introduction.
var unkeyedCommentaryThenKeyedFinalDone = [][]byte{
	[]byte(`data: {"type":"response.created","response":{"id":"r5","model":"gpt-5.4"}}`),
	[]byte(`data: {"type":"response.output_item.added","item":{"type":"message","role":"assistant","phase":"commentary"}}`),
	[]byte(`data: {"type":"response.output_text.delta","delta":"Checking now."}`),
	[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Final answer."}]}}`),
	[]byte(`data: {"type":"response.completed","response":{"id":"r5","status":"completed"}}`),
}

func TestCommentaryContentOptIn_KeyedFinalDoneNotMatchedToUnkeyedCommentary(t *testing.T) {
	t.Run("with_header_both_texts_are_content_in_order", func(t *testing.T) {
		content, reasoning, _ := collectCommentaryStream(commentaryContentCtx(true), unkeyedCommentaryThenKeyedFinalDone)
		if want := "Checking now.\n\nFinal answer."; content != want {
			t.Fatalf("content = %q, want %q", content, want)
		}
		if reasoning != "" {
			t.Fatalf("reasoning_content = %q, want empty", reasoning)
		}
	})
	t.Run("without_header_control", func(t *testing.T) {
		content, reasoning, _ := collectCommentaryStream(commentaryContentCtx(false), unkeyedCommentaryThenKeyedFinalDone)
		if content != "Final answer." {
			t.Fatalf("content = %q, want %q", content, "Final answer.")
		}
		if reasoning != "Checking now." {
			t.Fatalf("reasoning_content = %q, want %q", reasoning, "Checking now.")
		}
	})
}
