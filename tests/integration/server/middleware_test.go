package server_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/rs/cors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/legrch/netgex/httpx"
	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/server"
)

// account is the test service, with an HTTP handler of its own that panics.
type account struct{ *fake.Account }

func (a account) RegisterGRPC(s *grpc.Server) { testapi.RegisterAccountServer(s, a) }

func (account) RegisterHTTP(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error {
	err := mux.HandlePath(http.MethodGet, "/panic", func(http.ResponseWriter, *http.Request, map[string]string) { panic("boom") })
	if err != nil {
		return err
	}
	// Keeps nothing of the files in memory, and answers with their number on the disk
	err = mux.HandlePath(http.MethodPost, "/upload", func(w http.ResponseWriter, r *http.Request, _ map[string]string) {
		err := r.ParseMultipartForm(-10 << 20)
		files, _ := os.ReadDir(os.TempDir())
		_, _ = fmt.Fprint(w, len(files), err)
	})
	if err != nil {
		return err
	}
	return testapi.RegisterAccountHandlerFromEndpoint(ctx, mux, endpoint, opts)
}

func TestServer_HTTPMiddleware(t *testing.T) {
	reported := make(chan any, 1)
	r := start(t,
		server.WithServices(account{&fake.Account{}}),
		server.WithGatewayCORS(cors.Options{AllowedOrigins: []string{"https://app.example"}}),
		server.WithHTTPMiddleware(httpx.Recover(func(_ *http.Request, value any, _ []byte) { reported <- value })),
		server.WithHTTPMiddleware(httpx.LimitBody(64), httpx.HeadAsGet))

	for name, tt := range map[string]struct {
		method, path, body string
		code               int
		want               string
	}{
		"a method":           {http.MethodPost, "/v1/account", `{"name":"two"}`, http.StatusOK, "two"},
		"a long body":        {http.MethodPost, "/v1/account", strings.Repeat(" ", 65), http.StatusRequestEntityTooLarge, "too large"},
		"HEAD of a method":   {http.MethodHead, "/v1/account", "", http.StatusOK, ""},
		"HEAD of the health": {http.MethodHead, "/health", "", http.StatusOK, ""},
		"HEAD of nothing":    {http.MethodHead, "/v1/none", "", http.StatusNotFound, ""},
		"a panic":            {http.MethodGet, "/panic", "", http.StatusInternalServerError, "internal error"},
	} {
		t.Run(name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), tt.method, r.httpURL+tt.path, strings.NewReader(tt.body))
			require.NoError(t, err)
			req.Header.Set("Origin", "https://app.example")
			resp, err := noKeepAlive.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, tt.code, resp.StatusCode, string(body))
			assert.Contains(t, string(body), tt.want)
			assert.Equal(t, "https://app.example", resp.Header.Get("Access-Control-Allow-Origin"), "a page can read every answer")
		})
	}
	assert.Equal(t, "boom", testkit.Receive(t, reported))
	require.NoError(t, r.stop(t))
}

// The gateway gives a handler a copy of the request, so net/http cannot remove its files.
func TestServer_RemovesTheFilesOfAnUpload(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	for name, options := range map[string][]server.Option{
		"alone":        nil,
		"with a limit": {server.WithHTTPMiddleware(httpx.LimitBody(1 << 20))},
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t, append(options, server.WithServices(account{&fake.Account{}}))...)
			var form bytes.Buffer
			parts := multipart.NewWriter(&form)
			file, err := parts.CreateFormFile("file", "name")
			require.NoError(t, err)
			_, err = file.Write(make([]byte, 1000))
			require.NoError(t, err)
			require.NoError(t, parts.Close())
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, r.httpURL+"/upload", &form)
			require.NoError(t, err)
			req.Header.Set("Content-Type", parts.FormDataContentType())
			resp, err := noKeepAlive.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, "1 <nil>", string(body))
			require.NoError(t, r.stop(t))
			left, err := os.ReadDir(os.TempDir())
			require.NoError(t, err)
			assert.Empty(t, left)
		})
	}
}
