package gateway

import (
	"fmt"
	"net/http"
	"runtime/debug"
	"sync/atomic"
)

// turnPanicResponseWriter tracks whether the response has started (headers
// sent, a byte written, or a flush) so the recover middleware knows whether
// a JSON error is still deliverable after a panic (bd-gt3d). httptest's
// recorder does not expose this, and the production http.response does not
// either, so the middleware carries its own tracker.
type turnPanicResponseWriter struct {
	http.ResponseWriter
	wroteHeader atomic.Bool
}

func (w *turnPanicResponseWriter) WriteHeader(code int) {
	w.wroteHeader.Store(true)
	w.ResponseWriter.WriteHeader(code)
}

func (w *turnPanicResponseWriter) Write(b []byte) (int, error) {
	w.wroteHeader.Store(true)
	return w.ResponseWriter.Write(b)
}

func (w *turnPanicResponseWriter) Flush() {
	w.wroteHeader.Store(true)
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *turnPanicResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// recoverTurnPanics is the recover middleware for turn-running HTTP
// endpoints (bd-gt3d). A panic that unwinds past the handler - a bug in
// handler code outside the turn body, or in any future turn-running
// endpoint - is caught here instead of reaching net/http's per-connection
// recover, which closes the connection with zero bytes written (clients
// observe an empty reply, indistinguishable from a dead gateway, and wake
// scripts retry a turn that will panic again).
//
// On a recovered panic it logs the panic value and stack, then answers 500
// with the bd-tgy6 JSON error shape (code "turn_panic") - unless the
// response has already started, in which case writing anything would
// corrupt the stream, so it only logs and lets the connection close. The
// turn body itself is NOT covered here: TurnRunner.Run already recovers
// turn-body panics (bd-ufx7), including turns run on their own goroutines,
// where a handler middleware could never see them.
func (g *Gateway) recoverTurnPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ww := &turnPanicResponseWriter{ResponseWriter: w}
		defer func() {
			if p := recover(); p != nil {
				panicValue := fmt.Sprintf("%v", p)
				stack := string(debug.Stack())
				g.logger.Error("panic recovered in HTTP handler",
					"path", r.URL.Path, "panic", panicValue, "stack", stack)
				if ww.wroteHeader.Load() {
					// Response already started: injecting JSON here would
					// corrupt the stream. Log only; the connection closes.
					return
				}
				writeJSONErrorWithDetails(ww, http.StatusInternalServerError,
					"turn_panic", "agent turn panicked", panicValue)
			}
		}()
		next.ServeHTTP(ww, r)
	})
}
