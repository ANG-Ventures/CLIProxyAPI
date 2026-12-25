package resetweighted

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// TestPollUsageAceMatchesWholeLoginName: sub-vps-1 is a prefix of sub-vps-12, so a
// login takes a feed row only when the row's key appears as a whole name.
func TestPollUsageAceMatchesWholeLoginName(t *testing.T) {
	const (
		row1  = `{"key":"sub-vps-1","windows":[{"key":"seven_day","pct":11}]}`
		row12 = `{"key":"sub-vps-12","windows":[{"key":"seven_day","pct":88}]}`
	)
	// The forms a login's name is stored in: Claude auth file name, email, label.
	entries := []hostAuthEntry{
		{ID: "file-1", Name: "claude-sub-vps-1@example.com.json"},
		{ID: "file-12", Name: "claude-sub-vps-12@example.com.json"},
		{ID: "email-1", Email: "sub-vps-1@example.com"},
		{ID: "email-12", Email: "sub-vps-12@example.com"},
		{ID: "label-1", Label: "Sub-VPS-1 (Ultra)"},
		{ID: "label-12", Label: "Sub-VPS-12 (Ultra)"},
	}
	for _, tc := range []struct {
		name, rows string
		want12     float64 // 0 = no row for sub-vps-12, so its logins stay unknown
	}{
		{"only sub-vps-1 in the feed", row1, 0},
		{"both in the feed", row1 + "," + row12, 88},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1_798_000_000, 0)
			body := []byte(`{"providers":[{"id":"claude","accounts":[` + tc.rows + `]}]}`)
			engine := NewEngine(DefaultRuntimeConfig(), nil)
			poller := NewPoller(engine, func(string, []byte) ([]byte, error) {
				return json.Marshal(pluginapi.HTTPResponse{StatusCode: http.StatusOK, Body: body})
			})
			if errPoll := poller.pollUsageAce(engine.Config(), entries, now); errPoll != nil {
				t.Fatalf("pollUsageAce: %v", errPoll)
			}
			for _, form := range []string{"file", "email", "label"} {
				for id, want := range map[string]float64{form + "-1": 11, form + "-12": tc.want12} {
					got := 0.0
					if q := engine.quotaFor(id); q != nil {
						got = q.Long.Used
					}
					if got != want {
						t.Errorf("%s: weekly used = %v, want %v", id, got, want)
					}
				}
			}
		})
	}
}
