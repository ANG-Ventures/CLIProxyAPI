package helps

import (
	"context"
	"net/http"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
)

// WithCodexCommentaryPolicy keeps an in-flight stream's policy stable across
// config reloads. It changes protocol display/replay only, not the payload rules.
func WithCodexCommentaryPolicy(ctx context.Context, cfg *config.Config) context.Context {
	enabled := translatorcommon.VisibleCodexCommentary(ctx)
	if cfg != nil && cfg.Client.Claude.ShowCodexCommentary {
		enabled = true
	}
	return translatorcommon.WithVisibleCodexCommentary(ctx, enabled)
}

// WithCodexChatCommentaryPolicy snapshots the fleet opt-in header
// (X-CPA-Codex-Commentary: content) for the Chat Completions response
// translator. Request headers come from the executor options, else from the
// inbound gin request. Without the header the upstream routing
// (commentary -> reasoning_content) is unchanged.
func WithCodexChatCommentaryPolicy(ctx context.Context, headers http.Header) context.Context {
	if translatorcommon.CodexChatCommentaryAsContent(ctx) {
		return ctx
	}
	if headers == nil && ctx != nil {
		if ginCtx := ginContextFrom(ctx); ginCtx != nil && ginCtx.Request != nil {
			headers = ginCtx.Request.Header
		}
	}
	if !translatorcommon.CodexChatCommentaryContentRequested(headers) {
		return ctx
	}
	return translatorcommon.WithCodexChatCommentaryAsContent(ctx, true)
}
