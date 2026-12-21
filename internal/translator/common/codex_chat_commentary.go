package common

import (
	"context"
	"net/http"
	"strings"
)

// CodexChatCommentaryHeader is the fleet request header that opts one Chat
// Completions request into receiving Codex phase=commentary text as
// message content instead of reasoning_content. Its only accepted value is
// CodexChatCommentaryContent; any other value (or no header) keeps upstream
// behaviour. Voice callers use it: their pre-tool sentence is speech.
const CodexChatCommentaryHeader = "X-CPA-Codex-Commentary"

// CodexChatCommentaryContent is the header value that selects content.
const CodexChatCommentaryContent = "content"

type codexChatCommentaryContentKey struct{}

// WithCodexChatCommentaryAsContent snapshots the per-request choice.
func WithCodexChatCommentaryAsContent(ctx context.Context, enabled bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, codexChatCommentaryContentKey{}, enabled)
}

// CodexChatCommentaryAsContent reports whether this request opted in.
func CodexChatCommentaryAsContent(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	enabled, _ := ctx.Value(codexChatCommentaryContentKey{}).(bool)
	return enabled
}

// CodexChatCommentaryContentRequested reports whether the request headers
// carry X-CPA-Codex-Commentary: content.
func CodexChatCommentaryContentRequested(headers http.Header) bool {
	if headers == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(headers.Get(CodexChatCommentaryHeader)), CodexChatCommentaryContent)
}
