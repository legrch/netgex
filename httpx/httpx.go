// Package httpx has middlewares for the HTTP side of a server: pass them to
// server.WithHTTPMiddleware. They work around any http.Handler.
package httpx

import (
	"net/http"

	"github.com/legrch/netgex/internal/safe"
)

const (
	tooLarge = `{"code":3,"message":"http: request body too large","details":[]}`
	internal = `{"code":13,"message":"internal error","details":[]}`
)

// answer writes an error the way grpc-gateway does.
func answer(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body + "\n"))
}

// LimitBody bounds the body of a request to a number of bytes. See LimitBodyFunc.
func LimitBody(limit int64) func(http.Handler) http.Handler {
	return LimitBodyFunc(func(*http.Request) int64 { return limit })
}

// LimitBodyFunc bounds the body of a request to the number of bytes that limit returns
// for it, such as more for the path of an upload. A negative number sets no bound.
//
// A request that declares a longer body is answered 413 before anything reads it. The
// body of one that does not declare it ends with *http.MaxBytesError at the bound, which
// grpc-gateway answers with 400.
func LimitBodyFunc(limit func(r *http.Request) int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if bound := limit(r); bound >= 0 {
				if r.ContentLength > bound {
					w.Header().Set("Connection", "close") // the body is not read
					answer(w, http.StatusRequestEntityTooLarge, tooLarge)
					return
				}
				limited := *r // a handler must not change the request it was given
				limited.Body = http.MaxBytesReader(w, r.Body, bound)
				r = &limited
			}
			next.ServeHTTP(w, r)
		})
	}
}

// HeadAsGet answers a HEAD request like the GET request for the same address, without
// the body. grpc-gateway has no HEAD routes and answers 501, while uptime checkers and
// link previews ask with HEAD. The handler does all the work of a GET. It never sees
// HEAD, so do not use it when one of yours treats HEAD differently.
func HeadAsGet(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			// On a copy: net/http drops the body by the method of its own request
			get := *r
			get.Method = http.MethodGet
			r = &get
		}
		next.ServeHTTP(w, r)
	})
}

// Report receives the value and the stack of a panic, for a log or a counter. It runs on
// the goroutine of the request. A panic of its own is dropped. The path of the request
// may have private information in it.
type Report func(r *http.Request, value any, stack []byte)

// Recover answers 500 when a handler panics, and reports the panic. Without it net/http
// writes the panic to the error log of the server and closes the connection. When a part
// of the response has been sent the connection is closed all the same: the client must
// not take that part for the whole. A panic with http.ErrAbortHandler asks for just that
// and is not reported.
//
// It is for handlers that run in the HTTP server itself. The gRPC server has its own
// recovery. It panics if report is nil: a panic must not disappear.
func Recover(report Report) func(http.Handler) http.Handler {
	if report == nil {
		panic("httpx: nil report")
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			watched := &watchedWriter{ResponseWriter: w}
			safe.Call(func() { next.ServeHTTP(watched, r) }, func(value any, stack []byte) {
				if value == http.ErrAbortHandler { //nolint:errorlint // net/http compares it so
					panic(value)
				}
				safe.Call(func() { report(r, value, stack) }, func(any, []byte) {})
				if watched.started {
					panic(http.ErrAbortHandler)
				}
				// They describe the response that was not sent
				for _, name := range []string{
					"Content-Length", "Content-Encoding", "Content-Disposition", "Content-Range", "Etag", "Last-Modified",
				} {
					w.Header().Del(name)
				}
				answer(w, http.StatusInternalServerError, internal)
			})
		})
	}
}

// watchedWriter knows whether a part of the response has been sent.
type watchedWriter struct {
	http.ResponseWriter
	started bool
}

// WriteHeader implements http.ResponseWriter. The response comes after those below 200.
func (w *watchedWriter) WriteHeader(code int) {
	if code >= http.StatusOK || code == http.StatusSwitchingProtocols {
		w.started = true
	}
	w.ResponseWriter.WriteHeader(code)
}

// Write implements http.ResponseWriter.
func (w *watchedWriter) Write(b []byte) (int, error) {
	w.started = true
	return w.ResponseWriter.Write(b)
}

// FlushError is what http.ResponseController calls.
func (w *watchedWriter) FlushError() error {
	w.started = true
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Flush implements http.Flusher, which streams ask for.
func (w *watchedWriter) Flush() { _ = w.FlushError() }

// Unwrap lets http.ResponseController reach the rest.
func (w *watchedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
