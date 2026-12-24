package httpx

import (
	"bytes"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type response struct {
	code   int
	header http.Header
	body   string
}

// serve starts a server and returns what sends requests to it.
func serve(t *testing.T, h http.Handler) func(method, path string, body io.Reader) (response, error) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return func(method, path string, body io.Reader) (response, error) {
		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, body)
		require.NoError(t, err)
		resp, err := srv.Client().Do(req)
		if err != nil {
			return response{}, err
		}
		defer func() { _ = resp.Body.Close() }()
		text, err := io.ReadAll(resp.Body)
		return response{resp.StatusCode, resp.Header, string(text)}, err
	}
}

// echo answers with the body, or with 400 when it cannot be read.
var echo = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLong *http.MaxBytesError
		if !errors.As(err, &tooLong) {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_, _ = w.Write(body)
})

// undeclared hides the length of a body.
type undeclared struct{ io.Reader }

func TestLimitBody(t *testing.T) {
	limit := func(r *http.Request) int64 {
		switch r.URL.Path {
		case "/upload":
			return 8
		case "/any":
			return -1
		}
		return 4
	}
	send := serve(t, LimitBodyFunc(limit)(echo))
	for name, tt := range map[string]struct {
		path string
		body io.Reader
		code int
		want string
	}{
		"within":               {"/", strings.NewReader("1234"), http.StatusOK, "1234"},
		"above":                {"/", strings.NewReader("12345"), http.StatusRequestEntityTooLarge, tooLarge + "\n"},
		"within, undeclared":   {"/", undeclared{strings.NewReader("1234")}, http.StatusOK, "1234"},
		"above, undeclared":    {"/", undeclared{strings.NewReader("12345")}, http.StatusBadRequest, ""},
		"no body":              {"/", http.NoBody, http.StatusOK, ""},
		"a path of its own":    {"/upload", strings.NewReader("12345678"), http.StatusOK, "12345678"},
		"above it":             {"/upload", strings.NewReader("123456789"), http.StatusRequestEntityTooLarge, tooLarge + "\n"},
		"a path without limit": {"/any", strings.NewReader("123456789"), http.StatusOK, "123456789"},
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := send(http.MethodPost, tt.path, tt.body)
			require.NoError(t, err)
			assert.Equal(t, tt.code, resp.code)
			assert.Equal(t, tt.want, resp.body)
		})
	}

	resp, err := serve(t, LimitBody(0)(echo))(http.MethodPost, "/", strings.NewReader("1"))
	require.NoError(t, err)
	assert.Equal(t, http.StatusRequestEntityTooLarge, resp.code, "zero is a limit")
}

// net/http removes the files of an upload from the request that it made, not from a copy.
func TestLimitBody_RemovesTheFilesOfAnUpload(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	files := func() int {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		return len(entries)
	}
	var form bytes.Buffer
	parts := multipart.NewWriter(&form)
	file, err := parts.CreateFormFile("file", "name")
	require.NoError(t, err)
	_, err = file.Write(make([]byte, 1000))
	require.NoError(t, err)
	require.NoError(t, parts.Close())

	during := 0
	h := LimitBody(1 << 20)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// Without memory for the files; the reader keeps some for the rest of the form
		assert.NoError(t, r.ParseMultipartForm(-10<<20))
		during = files()
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", &form)
	req.Header.Set("Content-Type", parts.FormDataContentType())
	h.ServeHTTP(httptest.NewRecorder(), req)
	assert.Equal(t, 1, during, "the upload had no file")
	assert.Zero(t, files())
}

// The answer must not wait for the rest of a body that is too long already.
func TestLimitBody_AnswersAtOnce(t *testing.T) {
	send := serve(t, Recover(func(*http.Request, any, []byte) {})(LimitBody(4)(echo)))
	body, rest := io.Pipe()
	defer func() { _ = rest.Close() }()
	go func() { _, _ = rest.Write([]byte("12345")) }()
	resp, err := send(http.MethodPost, "/", body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, resp.code)
}

// The answer to HEAD is complete with the first flush, so a stream must not go on.
func TestHeadAsGet_EndsAStream(t *testing.T) {
	ended := make(chan struct{}, 1)
	send := serve(t, HeadAsGet(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Kind", "stream")
		_, _ = w.Write([]byte("one"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		ended <- struct{}{}
	})))
	resp, err := send(http.MethodHead, "/", http.NoBody)
	require.NoError(t, err)
	assert.Equal(t, "stream", resp.header.Get("Kind"))
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the stream goes on")
	}
}

func TestHeadAsGet(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Seen", r.Method)
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
		}
		_, _ = w.Write([]byte("body"))
	})
	send := serve(t, HeadAsGet(mux))

	resp, err := send(http.MethodHead, "/", http.NoBody)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.code)
	assert.Equal(t, http.MethodGet, resp.header.Get("Seen"))
	assert.Equal(t, "4", resp.header.Get("Content-Length"), "it is that of the GET")
	assert.Empty(t, resp.body)

	resp, err = send(http.MethodPost, "/", http.NoBody)
	require.NoError(t, err)
	assert.Equal(t, http.StatusAccepted, resp.code)
	assert.Equal(t, "body", resp.body)
}

func TestRecover(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/fine", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("fine")) })
	mux.HandleFunc("/before", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.Header().Set("Kept", "yes")
		w.WriteHeader(http.StatusEarlyHints)
		panic("boom")
	})
	mux.HandleFunc("/written", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 10_000)))
		panic("boom")
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK); panic("boom") })
	mux.HandleFunc("/flushed", func(w http.ResponseWriter, _ *http.Request) { w.(http.Flusher).Flush(); panic("boom") })
	mux.HandleFunc("/abort", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	mux.HandleFunc("/controller", func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("/hijacked", func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 202 Accepted\r\nContent-Length: 0\r\n\r\n"))
		defer func() { _ = conn.Close() }()
		panic("boom")
	})
	reported := make(chan string, 1)
	send := serve(t, Recover(func(r *http.Request, value any, stack []byte) {
		if strings.Contains(string(stack), "httpx_test.go") {
			reported <- r.URL.Path + " " + value.(string)
		}
		panic("the report")
	})(mux))

	for _, path := range []string{"/fine", "/controller"} {
		resp, err := send(http.MethodGet, path, http.NoBody)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.code)
	}

	resp, err := send(http.MethodGet, "/before", http.NoBody)
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, resp.code)
	assert.JSONEq(t, internal, resp.body)
	assert.Equal(t, "yes", resp.header.Get("Kept"), "such as those of CORS")
	assert.Equal(t, "/before boom", <-reported)

	for _, path := range []string{"/written", "/status", "/flushed"} {
		_, err := send(http.MethodGet, path, http.NoBody)
		require.Error(t, err, "%s: a part must not look like the whole", path)
		assert.Equal(t, path+" boom", <-reported)
	}
	resp, err = send(http.MethodGet, "/hijacked", http.NoBody)
	require.NoError(t, err)
	assert.Equal(t, http.StatusAccepted, resp.code, "the connection is the handler's")
	assert.Equal(t, "/hijacked boom", <-reported)
	_, err = send(http.MethodGet, "/abort", http.NoBody)
	require.Error(t, err)
	assert.Empty(t, reported)

	assert.Panics(t, func() { Recover(nil) })
}
