package executor_test

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// postLog records the attempt id in force at each upstream POST.
type postLog struct {
	mu  sync.Mutex
	ids []string
}

func (l *postLog) add(req *http.Request) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ids = append(l.ids, coreusage.AttemptIDFromContext(req.Context()))
	return len(l.ids)
}

func (l *postLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.ids...)
}

func requireDistinctPostIDs(t *testing.T, ids []string, want int) {
	t.Helper()
	if len(ids) != want {
		t.Fatalf("upstream POSTs = %d, want %d", len(ids), want)
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !rowsAttemptRE.MatchString(id) || seen[id] {
			t.Fatalf("upstream POSTs do not each have their own attempt id: %v", ids)
		}
		seen[id] = true
	}
}

// A rejected zstd body is sent again as plaintext: two POSTs, two attempt ids. The header and the
// single usage row name the POST that decided the answer.
func TestAttemptPostsCompressionFallbackMintsAnIDPerPost(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, served := range []bool{true, false} {
			t.Run(streamName(stream)+map[bool]string{true: "/served", false: "/failed"}[served], func(t *testing.T) {
				cfg := &config.Config{}
				cfg.Codex.UpstreamRequestCompression = true
				posts := &postLog{}
				var encodings []string
				rig := newRowsRig(t, cfg, func(req *http.Request) (*http.Response, error) {
					encodings = append(encodings, req.Header.Get("Content-Encoding"))
					if posts.add(req) == 1 {
						return reply(req, http.StatusBadRequest, "application/json", io.NopCloser(strings.NewReader(`{"error":{"message":"bad encoding"}}`))), nil
					}
					if !served {
						return reply(req, http.StatusBadRequest, "application/json", io.NopCloser(strings.NewReader(`{"error":{"message":"bad request","type":"invalid_request_error"}}`))), nil
					}
					return sse(req, rowsCreated, rowsDelta, rowsCompleted), nil
				})
				resp, err := rig.post(t.Context(), stream)
				if err != nil {
					t.Fatal(err)
				}
				body := readAll(t, resp)
				if (resp.StatusCode == http.StatusOK) != served {
					t.Fatalf("status %d: %s", resp.StatusCode, body)
				}
				if len(encodings) != 2 || encodings[0] != "zstd" || encodings[1] != "" {
					t.Fatalf("wire encodings = %q, want zstd then plaintext", encodings)
				}
				ids := posts.all()
				requireDistinctPostIDs(t, ids, 2)
				row := requireOneAttemptRow(t, rig.rows(), 1, resp.Header.Get("x-pool-route-id"))
				if row.AttemptID != ids[1] || row.Failed == served {
					t.Fatalf("row %+v does not describe the second POST %s", row, ids[1])
				}
			})
		}
	}
}

// The conductor runs the executor again in the same attempt context after a 401 refresh. Each run
// is its own POST and publishes its own row.
func TestAttemptPostsUnauthorizedRefreshMintsAnIDPerPost(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(streamName(stream), func(t *testing.T) {
			posts := &postLog{}
			rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
				if posts.add(req) == 1 {
					return reply(req, http.StatusUnauthorized, "application/json", io.NopCloser(strings.NewReader(`{"error":{"message":"expired","code":"token_expired"}}`))), nil
				}
				return sse(req, rowsCreated, rowsDelta, rowsCompleted), nil
			})
			resp, err := rig.post(t.Context(), stream)
			if err != nil {
				t.Fatal(err)
			}
			if body := readAll(t, resp); resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d: %s", resp.StatusCode, body)
			}
			ids := posts.all()
			requireDistinctPostIDs(t, ids, 2)
			rows := rig.rows()
			if len(rows) != 2 || rows[0].AttemptID != ids[0] || !rows[0].Failed || rows[1].AttemptID != ids[1] || rows[1].Failed {
				t.Fatalf("rows %+v do not match POSTs %v", rows, ids)
			}
			if route := resp.Header.Get("x-pool-route-id"); route != ids[1] {
				t.Fatalf("x-pool-route-id = %s, want the serving POST %s", route, ids[1])
			}
		})
	}
}
