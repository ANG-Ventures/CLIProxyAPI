package logging

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func servedEngine(h gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(CPATraceIDMiddleware())
	e.GET("/x", h)
	return e
}

func doServed(t *testing.T, h gin.HandlerFunc) http.Header {
	t.Helper()
	rec := httptest.NewRecorder()
	servedEngine(h).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	return rec.Header()
}

var (
	idxA = "0123456789abcdef"
	idxB = "fedcba9876543210"
	ridA = strings.Repeat("a", 32)
	ridB = strings.Repeat("b", 32)
)

// armedReceipt is the receipt as the conductor holds it: created by the handler, armed on
// conductor entry (executor.AcceptAttemptReceipt).
func armedReceipt(c *gin.Context) CPAAttemptReceipt {
	r := GinCPAAttemptReceipt(c)
	r.Arm()
	return r
}

func TestWireIdentityHeaderContract(t *testing.T) {
	cases := []struct {
		name, wantServed, wantRoute string
		h                           gin.HandlerFunc
	}{
		{"served 200 json", idxA, ridA, func(c *gin.Context) {
			r := armedReceipt(c)
			r.Dispatched(ridA)
			r.Served(idxA, ridA)
			c.JSON(200, gin.H{"ok": true})
		}},
		{"served stream (Write before WriteHeader)", idxA, ridA, func(c *gin.Context) {
			armedReceipt(c).Served(idxA, ridA)
			c.Header("Content-Type", "text/event-stream")
			_, _ = c.Writer.Write([]byte("data: x\n\n"))
			c.Writer.Flush()
		}},
		{"retry switched seats: confirmed attempt wins", idxB, ridB, func(c *gin.Context) {
			r := armedReceipt(c)
			r.Dispatched(ridA)
			r.Dispatched(ridB)
			r.Served(idxB, ridB)
			c.JSON(200, gin.H{})
		}},
		{"no dispatch: none, route absent", "none", "", func(c *gin.Context) {
			armedReceipt(c)
			c.JSON(503, gin.H{"error": "auth_unavailable"})
		}},
		{"all dispatched attempts failed: none + last dispatched route", "none", ridB, func(c *gin.Context) {
			r := armedReceipt(c)
			r.Dispatched(ridA)
			r.Dispatched(ridB)
			c.JSON(429, gin.H{})
		}},
		{"2xx committed before confirm: absent, never none", "", "", func(c *gin.Context) {
			r := armedReceipt(c)
			r.Dispatched(ridA)
			c.Writer.WriteHeader(200)
			c.Writer.WriteHeaderNow()
			r.Served(idxA, ridA)
			_, _ = c.Writer.Write([]byte(": keepalive\n\n"))
		}},
		{"not armed (non-execution route)", "", "", func(c *gin.Context) { c.JSON(404, gin.H{}) }},
		{"receipt created, never reached the conductor (plugin dispatch) failed: absent", "", "", func(c *gin.Context) {
			GinCPAAttemptReceipt(c)
			c.JSON(502, gin.H{"error": "plugin failed"})
		}},
		{"upstream/caller copies stripped", "none", "", func(c *gin.Context) {
			armedReceipt(c)
			c.Header(CPAServedByHeader, "ffffffffffffffff")
			c.Header(CPARouteIDHeader, strings.Repeat("e", 32))
			c.JSON(502, gin.H{})
		}},
		{"unconfirmed 2xx: upstream copies stripped, nothing emitted", "", "", func(c *gin.Context) {
			armedReceipt(c)
			c.Header(CPAServedByHeader, "ffffffffffffffff")
			c.Header(CPARouteIDHeader, strings.Repeat("e", 32))
			c.JSON(200, gin.H{})
		}},
		{"unarmed route: copies stripped", "", "", func(c *gin.Context) {
			c.Header(CPAServedByHeader, "ffffffffffffffff")
			c.Header(CPARouteIDHeader, strings.Repeat("e", 32))
			c.JSON(200, gin.H{})
		}},
		{"upstream copy stripped on served 200", idxA, ridA, func(c *gin.Context) {
			armedReceipt(c).Served(idxA, ridA)
			c.Header(CPAServedByHeader, "ffffffffffffffff")
			c.Header(CPARouteIDHeader, strings.Repeat("e", 32))
			c.JSON(200, gin.H{})
		}},
		{"non-hex/email index never emitted", "none", ridA, func(c *gin.Context) {
			armedReceipt(c).Served("user@example.com", ridA)
			c.JSON(200, gin.H{})
		}},
		{"uppercase index rejected, dashed uuid route dropped", "none", "", func(c *gin.Context) {
			armedReceipt(c).Served("0123456789ABCDEF", "11111111-2222-3333-4444-555555555555")
			c.JSON(200, gin.H{})
		}},
		{"confirmed then handler failed non-2xx: none + that attempt", "none", ridA, func(c *gin.Context) {
			r := armedReceipt(c)
			r.Dispatched(ridA)
			r.Served(idxA, ridA)
			c.JSON(502, gin.H{"error": "stream closed before data"})
		}},
		{"malformed dispatched id ignored", "none", "", func(c *gin.Context) {
			r := armedReceipt(c)
			r.Dispatched("not-hex\r\nx: y")
			c.JSON(500, gin.H{})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := doServed(t, tc.h)
			if got := strings.Join(h.Values(CPAServedByHeader), ","); got != tc.wantServed {
				t.Fatalf("%s = %q, want %q", CPAServedByHeader, got, tc.wantServed)
			}
			if got := strings.Join(h.Values(CPARouteIDHeader), ","); got != tc.wantRoute {
				t.Fatalf("%s = %q, want %q", CPARouteIDHeader, got, tc.wantRoute)
			}
			for _, f := range []string{"X-CPA-Served-By", "X-CPA-Attempt-Id"} {
				if h.Get(f) != "" {
					t.Fatalf("forbidden header %s emitted", f)
				}
			}
		})
	}
}
