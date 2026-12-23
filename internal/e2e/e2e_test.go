// Package e2e runs a whole application as separate processes and uses it only from
// outside: over the network, a pipe, a command line, signals and its log.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	reflectionpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/legrch/netgex/internal/testapi"
)

const wait = 15 * time.Second

// The test binary is also the program under test, so the program is built with the
// same flags, -race included.
func TestMain(m *testing.M) {
	if mode := os.Getenv(envMode); mode != "" {
		os.Exit(run(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func TestOneMethodOnEveryTransport(t *testing.T) {
	t.Parallel()
	p := serveProcess(t, envJob+"=nightly")
	account := testapi.NewAccountClient(p.dial(t))

	_, err := account.Rename(t.Context(), &testapi.RenameRequest{Name: "by grpc"})
	require.NoError(t, err)
	code, body := p.account(t, http.MethodGet, "")
	assert.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, `{"name":"by grpc","plan":"free"}`, body)

	code, body = p.account(t, http.MethodPost, `{"name":"by http"}`)
	assert.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, `{"name":"by http","plan":"free"}`, body)
	assistant := p.assistant(t, token)
	text, ok := call(t, assistant, "show", nil)
	assert.True(t, ok)
	assert.JSONEq(t, `{"name":"by http"}`, text, "only the listed field leaves the process")

	_, ok = call(t, assistant, "rename", map[string]any{"name": "by mcp"})
	assert.True(t, ok)
	shown, err := account.Show(t.Context(), &emptypb.Empty{})
	require.NoError(t, err)
	assert.Equal(t, "by mcp", shown.GetName())

	p.waitFor(t, "protocol=schedule procedure=/netgex.testapi.v1.Workspace/Apply error=<nil>")
	require.NoError(t, p.stop(t))
	for _, protocol := range []string{"grpc", "mcp"} {
		assert.Contains(t, p.log.String(), "protocol="+protocol+" procedure=/netgex.testapi.v1.Account/Rename error=<nil>")
	}
}

func TestCommandLine(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		args   []string
		code   int
		stdout string
		stderr string
	}{
		"success":       {[]string{"show"}, 0, `{"name":"one","plan":"free"}`, "protocol=cli"},
		"with a flag":   {[]string{"apply", "--change", "x"}, 0, `{"revision":"1"}`, ""},
		"classified":    {[]string{"apply", "--change", "invalid"}, 1, "", "error: the name is not valid\n"},
		"private error": {[]string{"apply", "--change", "broken"}, 1, "", "error: internal error\n"},
		"panic":         {[]string{"apply", "--change", "panic"}, 1, "", "error: internal error\n"},
		"wrong command": {[]string{"shwo"}, 64, "", "unknown command"},
		"wrong flag":    {[]string{"apply", "--chnage", "x"}, 64, "", "chnage"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd := program(t, "cli", nil, tc.args...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			var exit *exec.ExitError
			if err != nil {
				require.ErrorAs(t, err, &exit)
			}
			assert.Equal(t, tc.code, cmd.ProcessState.ExitCode())
			if tc.stdout == "" {
				assert.Empty(t, stdout.String())
			} else {
				assert.JSONEq(t, tc.stdout, stdout.String())
			}
			assert.Contains(t, stderr.String(), tc.stderr)
		})
	}
}

func TestAssistantOverAPipe(t *testing.T) {
	t.Parallel()
	cmd := program(t, "mcp", nil)
	session, err := client().Connect(t.Context(), &sdk.CommandTransport{Command: cmd}, nil)
	require.NoError(t, err)
	tools, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	assert.Len(t, tools.Tools, 2)
	text, ok := call(t, session, "show", nil)
	assert.True(t, ok)
	assert.JSONEq(t, `{"name":"one"}`, text)
	require.NoError(t, session.Close())
	assert.Equal(t, 0, cmd.ProcessState.ExitCode())
}

// A failure looks right to every caller, its private text stays in the log, and the
// process goes on.
func TestFailures(t *testing.T) {
	t.Parallel()
	p := serveProcess(t)
	account, assistant := testapi.NewAccountClient(p.dial(t)), p.assistant(t, token)
	for _, tc := range []struct {
		name    string
		code    codes.Code
		http    int
		message string
		tool    string
		reason  string
	}{
		{"invalid", codes.InvalidArgument, http.StatusBadRequest, "the name is not valid", "the name is not valid", "NAME_INVALID"},
		{"broken", codes.Internal, http.StatusInternalServerError, "internal error", "internal error", ""},
		{"panic", codes.Internal, http.StatusInternalServerError, "internal error", "internal error", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := account.Rename(t.Context(), &testapi.RenameRequest{Name: tc.name})
			got := status.Convert(err)
			assert.Equal(t, tc.code, got.Code())
			assert.Equal(t, tc.message, got.Message())
			var reason string
			for _, detail := range got.Details() {
				if info, ok := detail.(*errdetails.ErrorInfo); ok {
					reason = info.GetReason()
				}
			}
			assert.Equal(t, tc.reason, reason)

			code, body := p.account(t, http.MethodPost, `{"name":"`+tc.name+`"}`)
			assert.Equal(t, tc.http, code)
			var answer struct{ Message string }
			require.NoError(t, json.Unmarshal([]byte(body), &answer), body)
			assert.Equal(t, tc.message, answer.Message)

			text, ok := call(t, assistant, "rename", map[string]any{"name": tc.name})
			assert.False(t, ok)
			assert.Equal(t, tc.tool, text)
			assert.NotContains(t, got.Proto().String()+body+text, private)
		})
	}
	_, err := account.Show(t.Context(), &emptypb.Empty{})
	require.NoError(t, err, "the process did not survive")
	require.NoError(t, p.stop(t))
	assert.Contains(t, p.log.String(), private)
	assert.Equal(t, 3, strings.Count(p.log.String(), "msg=panic "), "one panic for each caller")
}

// The budget of the server ends a call that waits forever.
func TestABudgetEndsACall(t *testing.T) {
	t.Parallel()
	p := serveProcess(t)
	_, err := testapi.NewAccountClient(p.dial(t)).Rename(t.Context(), &testapi.RenameRequest{Name: "hang"})
	assert.Equal(t, codes.Unavailable, status.Code(err))
	code, _ := p.account(t, http.MethodPost, `{"name":"hang"}`)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	require.NoError(t, p.stop(t))
}

func TestAnAssistantWithoutATokenIsRefused(t *testing.T) {
	t.Parallel()
	p := serveProcess(t)
	_, err := p.connect(t, "wrong")
	require.Error(t, err)
	require.NoError(t, p.stop(t))
	assert.NotContains(t, p.log.String(), "protocol=mcp")
}

// What an operator of the process relies on.
func TestOperations(t *testing.T) {
	t.Parallel()
	p := serveProcess(t)
	conn := p.dial(t)
	health, err := healthpb.NewHealthClient(conn).Check(t.Context(), &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	assert.Equal(t, healthpb.HealthCheckResponse_SERVING, health.GetStatus())

	reflection, err := reflectionpb.NewServerReflectionClient(conn).ServerReflectionInfo(t.Context())
	require.NoError(t, err)
	require.NoError(t, reflection.Send(&reflectionpb.ServerReflectionRequest{
		MessageRequest: &reflectionpb.ServerReflectionRequest_ListServices{},
	}))
	listed, err := reflection.Recv()
	require.NoError(t, err)
	assert.Contains(t, listed.String(), "netgex.testapi.v1.Account")
	require.NoError(t, reflection.CloseSend())

	for url, want := range map[string]string{
		"http://" + p.httpAddress + "/health":        "",
		"http://" + p.metricsAddress + "/metrics":    "netgex_grpc_panics_total",
		"http://" + p.pprofAddress + "/debug/pprof/": "goroutine",
	} {
		code, body := get(t, url)
		assert.Equal(t, http.StatusOK, code, url)
		assert.Contains(t, body, want, url)
	}
	require.NoError(t, p.stop(t))
}

// SIGTERM lets a call that runs finish, takes no new one and ends with code 0.
func TestStopFinishesARunningCall(t *testing.T) {
	t.Parallel()
	p := serveProcess(t, envJob+"=nightly")
	account := testapi.NewAccountClient(p.dial(t))
	answered := make(chan error, 1)
	go func() {
		_, err := account.Rename(context.WithoutCancel(t.Context()), &testapi.RenameRequest{Name: "slow"})
		answered <- err
	}()
	p.waitFor(t, "slow call started")
	require.NoError(t, p.stop(t))
	select {
	case err := <-answered:
		require.NoError(t, err)
	case <-time.After(wait):
		t.Fatal("the call got no answer")
	}
	_, err := new(net.Dialer).DialContext(t.Context(), "tcp", p.grpcAddress)
	assert.Error(t, err, "the port is still open")
}

func TestAnOccupiedPortEndsTheProgram(t *testing.T) {
	t.Parallel()
	p := serveProcess(t)
	second := program(t, "serve", append(p.env, envMCP+"="+freeAddress(t)))
	output, err := second.CombinedOutput()
	require.Error(t, err)
	assert.Equal(t, 1, second.ProcessState.ExitCode())
	assert.Contains(t, string(output), "address already in use")
	require.NoError(t, p.stop(t), "the first process was disturbed")
}

// Two replicas share one PostgreSQL. One runs the job, and when it is killed
// without a chance to clean up, the other takes over.
func TestAReplicaTakesOverTheJob(t *testing.T) {
	t.Parallel()
	const variable = "NETGEX_TEST_DATABASE_URL"
	database := os.Getenv(variable)
	if database == "" {
		t.Skip("set " + variable + " to run the test with PostgreSQL")
	}
	const started = "apply started"
	first := serveProcess(t, envJob+"=hang", envDatabase+"="+database)
	first.waitFor(t, started)
	second := serveProcess(t, envJob+"=hang", envDatabase+"="+database)
	time.Sleep(10 * jobEvery) // several turns of the second replica
	assert.NotContains(t, second.log.String(), started, "both replicas run the job")

	require.NoError(t, first.cmd.Process.Kill())
	<-first.done
	second.waitFor(t, started)
	require.NoError(t, second.stop(t))
}

type process struct {
	cmd *exec.Cmd
	env []string
	// log is complete only when the process has ended: before, a line may still be on
	// its way when the answer to the call is already here.
	log  *buffer
	done chan struct{} // closed when the process has ended
	err  error         // read it after done

	grpcAddress, httpAddress, metricsAddress, pprofAddress, mcpAddress string
}

// program prepares this binary to run as the program, without the settings of the
// developer's own environment that netgex would read.
func program(t *testing.T, mode string, env []string, args ...string) *exec.Cmd {
	t.Helper()
	path, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(path, args...) // the test ends it
	cmd.Env = append([]string{envMode + "=" + mode, "SPLASH_DISABLED=true", "CLOSE_TIMEOUT=5s"}, env...)
	cmd.Dir = t.TempDir()
	if mode == "serve" {
		_, err = cmd.StdinPipe() // see endWithTheTest
		require.NoError(t, err)
	}
	return cmd
}

func serveProcess(t *testing.T, env ...string) *process {
	t.Helper()
	p := &process{
		log: new(buffer), done: make(chan struct{}),
		grpcAddress: freeAddress(t), httpAddress: freeAddress(t), metricsAddress: freeAddress(t),
		pprofAddress: freeAddress(t), mcpAddress: freeAddress(t),
	}
	p.env = append([]string{
		"GRPC_ADDRESS=" + p.grpcAddress, "HTTP_ADDRESS=" + p.httpAddress, "METRICS_ADDRESS=" + p.metricsAddress,
		"PPROF_ADDRESS=" + p.pprofAddress, envMCP + "=" + p.mcpAddress,
	}, env...)
	p.cmd = program(t, "serve", p.env)
	p.cmd.Stdout, p.cmd.Stderr = p.log, p.log
	require.NoError(t, p.cmd.Start())
	go func() {
		p.err = p.cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		_ = p.cmd.Process.Kill()
		<-p.done
		if t.Failed() {
			t.Logf("log of the process:\n%s", p.log)
		}
	})
	require.Eventually(t, func() bool {
		select {
		case <-p.done:
			t.Fatalf("the program ended: %v", p.err)
		default:
		}
		for _, address := range []string{p.httpAddress, p.metricsAddress} {
			resp, err := fresh.Get("http://" + address + "/health") //nolint:noctx // the client has a timeout
			if err != nil {
				return false
			}
			_ = resp.Body.Close()
		}
		return true
	}, wait, 20*time.Millisecond, "the program did not start")
	return p
}

// stop asks the process to end, as an orchestrator does, and returns its result.
func (p *process) stop(t *testing.T) error {
	t.Helper()
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
	select {
	case <-p.done:
		return p.err
	case <-time.After(wait):
		return errors.New("the process did not end")
	}
}

func (p *process) waitFor(t *testing.T, text string) {
	t.Helper()
	require.Eventually(t, func() bool { return strings.Contains(p.log.String(), text) }, wait, 10*time.Millisecond, "no %q in the log", text)
}

func (p *process) dial(t *testing.T) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(p.grpcAddress, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// fresh keeps no connection, so that a stopping server does not wait for one.
var fresh = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

// account calls the methods of the account over HTTP.
func (p *process) account(t *testing.T, method, body string) (code int, answer string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, "http://"+p.httpAddress+"/v1/account", strings.NewReader(body))
	require.NoError(t, err)
	return do(t, req)
}

func get(t *testing.T, url string) (code int, answer string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	require.NoError(t, err)
	return do(t, req)
}

func do(t *testing.T, req *http.Request) (code int, answer string) {
	t.Helper()
	resp, err := fresh.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

func client() *sdk.Client {
	return sdk.NewClient(&sdk.Implementation{Name: "e2e-client", Version: "1"}, nil)
}

type bearer string

func (b bearer) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+string(b))
	return fresh.Transport.RoundTrip(req)
}

func (p *process) connect(t *testing.T, token string) (*sdk.ClientSession, error) {
	t.Helper()
	return client().Connect(t.Context(), &sdk.StreamableClientTransport{
		Endpoint: "http://" + p.mcpAddress, HTTPClient: &http.Client{Transport: bearer(token)}, DisableStandaloneSSE: true,
	}, nil)
}

func (p *process) assistant(t *testing.T, token string) *sdk.ClientSession {
	t.Helper()
	session, err := p.connect(t, token)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func call(t *testing.T, session *sdk.ClientSession, tool string, args any) (text string, ok bool) {
	t.Helper()
	res, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: tool, Arguments: args})
	require.NoError(t, err)
	require.Len(t, res.Content, 1)
	content, isText := res.Content[0].(*sdk.TextContent)
	require.True(t, isText)
	return content.Text, !res.IsError
}

func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	return listener.Addr().String()
}

// buffer collects the output of a process while the test reads it.
type buffer struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}
