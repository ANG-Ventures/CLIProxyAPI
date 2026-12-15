package helps

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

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

// A consumer that cancels and never reads again must not strand the executor
// goroutine: StopTranslatedClaudeStream gives up the terminal send within
// stopTranslatedStreamCanceledSendWait of ctx being done, so the executor's
// deferred close(out) runs. The one-slot channel is already full, as it is when
// the consumer stopped reading mid-stream.
func TestStopTranslatedClaudeStreamGivesUpWhenCanceledConsumerStopsReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		retained := error(errors.New("upstream error event"))
		out := make(chan cliproxyexecutor.StreamChunk, 1)
		out <- cliproxyexecutor.StreamChunk{Payload: []byte("unread")}
		start := time.Now()
		done := make(chan bool, 1)
		go func() {
			defer close(out)
			done <- StopTranslatedClaudeStream(ctx, &retained, nil, nil, out)
		}()

		var stopped bool
		select {
		case stopped = <-done:
		case <-time.After(stopTranslatedStreamCanceledSendWait + time.Second):
			t.Fatal("StopTranslatedClaudeStream blocked past its bound on a consumer that stopped reading")
		}
		if !stopped {
			t.Fatal("StopTranslatedClaudeStream() = false, want true")
		}
		if waited := time.Since(start); waited > stopTranslatedStreamCanceledSendWait {
			t.Fatalf("gave up after %v, want at most %v", waited, stopTranslatedStreamCanceledSendWait)
		}
		synctest.Wait()
		if chunk, ok := <-out; !ok || chunk.Err != nil {
			t.Fatalf("first chunk = %+v ok=%v, want the unread payload", chunk, ok)
		}
		if _, ok := <-out; ok {
			t.Fatal("out not closed after StopTranslatedClaudeStream gave up")
		}
	})
}
