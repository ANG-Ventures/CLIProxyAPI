package helps

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
)

func TestWithCodexChatCommentaryPolicy(t *testing.T) {
	hdr := func(v string) http.Header {
		h := http.Header{}
		if v != "" {
			h.Set("X-CPA-Codex-Commentary", v)
		}
		return h
	}
	cases := []struct {
		name    string
		headers http.Header
		want    bool
	}{
		{"absent", hdr(""), false},
		{"nil headers", nil, false},
		{"content", hdr("content"), true},
		{"content any case and space", hdr(" Content "), true},
		{"other value", hdr("reasoning"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithCodexChatCommentaryPolicy(context.Background(), tc.headers)
			if got := translatorcommon.CodexChatCommentaryAsContent(ctx); got != tc.want {
				t.Fatalf("CodexChatCommentaryAsContent = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("falls back to the inbound gin request", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Request.Header.Set("X-CPA-Codex-Commentary", "content")
		ctx := context.WithValue(context.Background(), "gin", c)
		if !translatorcommon.CodexChatCommentaryAsContent(WithCodexChatCommentaryPolicy(ctx, nil)) {
			t.Fatal("want opt-in from the gin request header")
		}
	})

	t.Run("does not ride the claude show-codex-commentary switch", func(t *testing.T) {
		ctx := translatorcommon.WithVisibleCodexCommentary(context.Background(), true)
		if translatorcommon.CodexChatCommentaryAsContent(WithCodexChatCommentaryPolicy(ctx, hdr(""))) {
			t.Fatal("claude commentary policy must not change chat completions")
		}
	})
}
