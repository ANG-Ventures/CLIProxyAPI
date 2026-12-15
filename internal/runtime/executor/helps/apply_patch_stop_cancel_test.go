package helps

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// The caller can cancel because it read the upstream's error event before the
// executor hands over the terminal error. StopTranslatedClaudeStream must still
// deliver it, so the conductor that drains the canceled stream can record it.
// synctest.Wait parks the test until the stopping goroutine has either returned
// or blocked on the send, so no receiver is ready while it decides.
func TestStopTranslatedClaudeStreamDeliversAfterCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		want := errors.New("upstream error event")
		retained := want
		out := make(chan cliproxyexecutor.StreamChunk)
		returned := make(chan bool, 1)
		go func() {
			returned <- StopTranslatedClaudeStream(ctx, &retained, nil, nil, out)
		}()
		synctest.Wait()

		select {
		case chunk := <-out:
			if !errors.Is(chunk.Err, want) {
				t.Fatalf("chunk.Err = %v, want %v", chunk.Err, want)
			}
		default:
			t.Fatal("StopTranslatedClaudeStream gave up on the terminal error because ctx was canceled")
		}
		if stopped := <-returned; !stopped {
			t.Fatal("StopTranslatedClaudeStream() = false, want true")
		}
		if retained != nil {
			t.Fatalf("retained error = %v, want nil after delivery", retained)
		}
	})
}
