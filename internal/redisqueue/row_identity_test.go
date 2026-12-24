package redisqueue

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

var (
	wireExecutionID = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._:-]{7,127}$`)
	freshUUID       = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

func newAttempt() string { return strings.ReplaceAll(uuid.NewString(), "-", "") }

// publishRows sends records through a real usage manager into the queue and returns the wire rows.
func publishRows(t *testing.T, ctx context.Context, records ...coreusage.Record) []map[string]any {
	t.Helper()
	manager := coreusage.NewManager(0)
	manager.SetQueueSink(&usageQueuePlugin{})
	for _, record := range records {
		manager.Publish(ctx, record)
	}
	manager.Stop()
	select {
	case <-manager.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("usage manager never drained")
	}
	var rows []map[string]any
	for _, payload := range PopOldest(len(records) + 8) {
		var row map[string]any
		if err := json.Unmarshal(payload, &row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	return rows
}

func field(row map[string]any, name string) string {
	value, _ := row[name].(string)
	return value
}

func TestQueueReplacesMalformedOrRepeatedExecutionIDs(t *testing.T) {
	withEnabledQueue(t, func() {
		valid := "exec:" + uuid.NewString()
		for name, supplied := range map[string]string{
			"malformed": "!", "too short": "abc1234", "too long": strings.Repeat("a", 129), "leading punctuation": "-" + uuid.NewString(),
			"inner space": "exec 12345678", "trailing newline kept out": "exec\n12345678", "well formed": valid,
		} {
			t.Run(name, func(t *testing.T) {
				ctx := coreusage.WithExecutionRequestID(t.Context(), supplied)
				rows := publishRows(t, ctx, coreusage.Record{Model: "context-1"}, coreusage.Record{Model: "context-2"}, coreusage.Record{Model: "explicit", RequestID: supplied})
				if len(rows) != 3 {
					t.Fatalf("rows = %d, want 3", len(rows))
				}
				seen := map[string]bool{}
				for i, row := range rows {
					id := field(row, "execution_id")
					if !wireExecutionID.MatchString(id) || seen[id] {
						t.Fatalf("row %d execution_id %q malformed or repeated", i, id)
					}
					seen[id] = true
					if i == 0 && supplied == valid {
						if id != valid {
							t.Fatalf("first use of a well-formed id became %q", id)
						}
					} else if !freshUUID.MatchString(id) {
						t.Fatalf("row %d execution_id %q is not a fresh UUID", i, id)
					}
				}
			})
		}
	})
}

// The sink is also a boundary of its own: a record handed to it directly is checked too.
func TestQueueSinkNeverEmitsMalformedIDs(t *testing.T) {
	withEnabledQueue(t, func() {
		(&usageQueuePlugin{}).HandleUsage(t.Context(), coreusage.Record{RequestID: "!", AttemptID: strings.ToUpper(newAttempt())})
		row := popSinglePayload(t)
		var id string
		if err := json.Unmarshal(row["execution_id"], &id); err != nil || !freshUUID.MatchString(id) {
			t.Fatalf("execution_id = %s", row["execution_id"])
		}
		requireMissingField(t, row, "attempt_id")
	})
}

func TestQueueDropsMalformedAttemptIDs(t *testing.T) {
	withEnabledQueue(t, func() {
		valid := newAttempt()
		ctx := coreusage.WithAttemptID(t.Context(), newAttempt())
		for _, malformed := range []string{"!", strings.Repeat("A", 32), valid[:31], valid + "0", uuid.NewString()} {
			rows := publishRows(t, ctx, coreusage.Record{AttemptID: malformed})
			if len(rows) != 1 {
				t.Fatalf("%q: rows = %d, want the row to go out", malformed, len(rows))
			}
			if got, present := rows[0]["attempt_id"]; present {
				t.Fatalf("%q went out as attempt_id %v", malformed, got)
			}
			rows = publishRows(t, coreusage.WithAttemptID(t.Context(), malformed), coreusage.Record{})
			if len(rows) != 1 || field(rows[0], "attempt_id") != "" {
				t.Fatalf("context-supplied %q: rows = %v", malformed, rows)
			}
		}
		if rows := publishRows(t, t.Context(), coreusage.Record{AttemptID: valid}); len(rows) != 1 || field(rows[0], "attempt_id") != valid {
			t.Fatalf("well-formed attempt id lost: %v", rows)
		}
	})
}

// The ingest treats one attempt_id on two rows as ambiguous, so only the first row keeps it.
func TestQueueCarriesAnAttemptIDOnOneRowOnly(t *testing.T) {
	withEnabledQueue(t, func() {
		attempt := newAttempt()
		rows := publishRows(t, coreusage.WithAttemptID(t.Context(), attempt), coreusage.Record{}, coreusage.Record{}, coreusage.Record{AttemptID: attempt})
		if len(rows) != 3 || field(rows[0], "attempt_id") != attempt || field(rows[1], "attempt_id") != "" || field(rows[2], "attempt_id") != "" {
			t.Fatalf("rows = %v", rows)
		}
	})
}

// With usage statistics off a served attempt adds no row. Home feedback rows, which the base
// branch also queues with statistics off, keep every field; attempt_id is the only addition.
func TestQueueRowsWithStatisticsDisabled(t *testing.T) {
	withEnabledQueue(t, func() {
		SetUsageStatisticsEnabled(false)
		attempt := newAttempt()
		served := coreusage.Record{RequestID: uuid.NewString(), AttemptID: attempt, AuthIndex: "0123456789abcdef", Provider: "codex", Model: "m", RequestedAt: time.Unix(1, 0)}
		if rows := publishRows(t, t.Context(), served); len(rows) != 0 {
			t.Fatalf("statistics off, yet queued %v", rows)
		}

		home := served
		home.SelectionID, home.HomeSelection = "selection", &coreusage.HomeSelection{Model: "m"}
		home.AttemptID = newAttempt()
		home.RequestID = uuid.NewString()
		with := publishRows(t, t.Context(), home)
		wantAttempt := home.AttemptID
		home.AttemptID, home.RequestID = "", uuid.NewString()
		without := publishRows(t, t.Context(), home)
		if len(with) != 1 || len(without) != 1 {
			t.Fatalf("home rows = %d and %d, want one each", len(with), len(without))
		}
		if field(with[0], "attempt_id") != wantAttempt {
			t.Fatalf("home row attempt_id = %v", with[0]["attempt_id"])
		}
		for _, name := range []string{"attempt_id", "execution_id"} {
			delete(with[0], name)
			delete(without[0], name)
		}
		a, _ := json.Marshal(with[0])
		b, _ := json.Marshal(without[0])
		if string(a) != string(b) {
			t.Fatalf("home rows differ beyond attempt_id:\n%s\n%s", a, b)
		}
	})
}
