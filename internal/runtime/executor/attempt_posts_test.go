package executor_test

import (
	"net/http"
	"regexp"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

var attemptIDRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

type upstreamPost struct{ id, seat, encoding string }

// postLog records the attempt id in force at each upstream POST.
type postLog struct {
	mu    sync.Mutex
	posts []upstreamPost
}

func (l *postLog) add(req *http.Request) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.posts = append(l.posts, upstreamPost{
		id: cliproxyexecutor.AttemptIDFromContext(req.Context()), seat: seatOf(req), encoding: req.Header.Get("Content-Encoding"),
	})
	return len(l.posts)
}

// requireNamed asserts that every upstream POST had its own attempt id and that the answer names
// the POST at index served: its id as route id, and its seat (or none for a failed answer).
func (l *postLog) requireNamed(t *testing.T, rig *rowsRig, header http.Header, posts, served int, ok bool) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.posts) != posts {
		t.Fatalf("upstream POSTs = %+v, want %d", l.posts, posts)
	}
	seen := map[string]bool{}
	for _, post := range l.posts {
		if !attemptIDRE.MatchString(post.id) || seen[post.id] {
			t.Fatalf("upstream POSTs do not each have their own attempt id: %+v", l.posts)
		}
		seen[post.id] = true
	}
	if route := header.Get("x-pool-route-id"); route != l.posts[served].id {
		t.Fatalf("x-pool-route-id = %q, want POST %d of %+v", route, served, l.posts)
	}
	servedBy := header.Get("x-pool-served-by")
	if !ok {
		if servedBy != "none" {
			t.Fatalf("x-pool-served-by = %q on a failed answer, want none", servedBy)
		}
		return
	}
	if seat := rig.seats[servedBy]; seat == "" || (seat != l.posts[served].seat && l.posts[served].seat != "refreshed") {
		t.Fatalf("x-pool-served-by = %q (seat %q), want the seat of %+v", servedBy, seat, l.posts[served])
	}
}

// The answer names the seat and the POST that served it, also when usage statistics are off.
func TestAttemptPostsServedAnswerNamesItsPost(t *testing.T) {
	for _, statistics := range []bool{true, false} {
		for _, stream := range []bool{false, true} {
			t.Run(map[bool]string{true: "statistics on/", false: "statistics off/"}[statistics]+streamName(stream), func(t *testing.T) {
				posts := &postLog{}
				rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
					posts.add(req)
					return sse(req, rowsCreated, rowsDelta, rowsCompleted), nil
				})
				redisqueue.SetUsageStatisticsEnabled(statistics)
				posts.requireNamed(t, rig, rig.answer(rowsModel, stream, http.StatusOK), 1, 0, true)
			})
		}
	}
}

// A retry on another seat names the seat and POST that answered; when both fail, the last POST.
func TestAttemptPostsRetryAcrossSeatsNamesTheAnsweringPost(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, ok := range []bool{true, false} {
			t.Run(streamName(stream)+map[bool]string{true: "/served", false: "/failed"}[ok], func(t *testing.T) {
				posts := &postLog{}
				rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
					if posts.add(req) == 1 || !ok {
						return rateLimited(req), nil
					}
					return sse(req, rowsCreated, rowsDelta, rowsCompleted), nil
				})
				status := map[bool]int{true: http.StatusOK, false: http.StatusTooManyRequests}[ok]
				posts.requireNamed(t, rig, rig.answer(rowsModel, stream, status), 2, 1, ok)
				if posts.posts[0].seat != rowsSeatA || posts.posts[1].seat != rowsSeatB {
					t.Fatalf("seats = %+v", posts.posts)
				}
			})
		}
	}
}

// A rejected zstd body is sent again as plaintext: two POSTs, two attempt ids. The header names
// the POST that decided the answer.
func TestAttemptPostsCompressionFallbackMintsAnIDPerPost(t *testing.T) {
	for _, tc := range []struct {
		name      string
		encodings []string
		ok        bool
	}{
		{"first body accepted", []string{"zstd"}, true},
		{"first rejected, second accepted", []string{"zstd", ""}, true},
		{"both rejected", []string{"zstd", ""}, false},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(tc.name+"/"+streamName(stream), func(t *testing.T) {
				posts := &postLog{}
				rig := newRowsRig(t, compressed(), func(req *http.Request) (*http.Response, error) {
					if posts.add(req) == len(tc.encodings) && tc.ok {
						return sse(req, rowsCreated, rowsDelta, rowsCompleted), nil
					}
					return jsonReply(req, http.StatusBadRequest, `{"error":{"message":"bad request","type":"invalid_request_error"}}`), nil
				})
				status := map[bool]int{true: http.StatusOK, false: http.StatusBadRequest}[tc.ok]
				posts.requireNamed(t, rig, rig.answer(rowsModel, stream, status), len(tc.encodings), len(tc.encodings)-1, tc.ok)
				for i, want := range tc.encodings {
					if posts.posts[i].encoding != want {
						t.Fatalf("wire encodings = %+v, want %q", posts.posts, tc.encodings)
					}
				}
			})
		}
	}
}

// The conductor runs the executor again in the same attempt context after a 401 refresh. Each run
// is its own POST.
func TestAttemptPostsUnauthorizedRefreshMintsAnIDPerPost(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(streamName(stream), func(t *testing.T) {
			posts := &postLog{}
			rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
				if posts.add(req) == 1 {
					return jsonReply(req, http.StatusUnauthorized, `{"error":{"message":"expired","code":"token_expired"}}`), nil
				}
				return sse(req, rowsCreated, rowsDelta, rowsCompleted), nil
			})
			header := rig.answer(rowsModel, stream, http.StatusOK)
			posts.requireNamed(t, rig, header, 2, 1, true)
			if got := rig.seats[header.Get("x-pool-served-by")]; got != rowsSeatA || posts.posts[1].seat != "refreshed" {
				t.Fatalf("served by %q after posts %+v, want seat A with its refreshed token", got, posts.posts)
			}
		})
	}
}
