// Package mcp_test signs an assistant in as the specification of MCP asks: the server
// of the tools names its authorization server, the user signs in there, and the token
// that the assistant gets is good for these tools only.
package mcp_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	"github.com/legrch/netgex/rpc"
	"github.com/legrch/netgex/transports/mcp"
)

const (
	clientID = "assistant"
	callback = "http://127.0.0.1/callback"
	scope    = "workspace:read"
	metadata = "/.well-known/oauth-protected-resource"
)

var impl = &sdk.Implementation{Name: "test", Version: "0"}

// grant is what an authorization server knows of a code or of a token.
type grant struct {
	user, resource, scope, challenge string
	expires                          time.Time
}

// authorizationServer is the least of OAuth 2.1 that MCP needs. Whoever comes to its
// page is signed in as user. Its addresses are not the usual ones, which a client would
// try without the metadata.
type authorizationServer struct {
	*httptest.Server
	user string

	mu     sync.Mutex
	codes  map[string]grant
	tokens map[string]grant
}

func newAuthorizationServer(t *testing.T, user string) *authorizationServer {
	t.Helper()
	a := &authorizationServer{user: user, codes: map[string]grant{}, tokens: map[string]grant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, oauthex.AuthServerMeta{
			Issuer: a.URL, AuthorizationEndpoint: a.URL + "/oauth/sign-in", TokenEndpoint: a.URL + "/oauth/exchange",
			ResponseTypesSupported: []string{"code"}, CodeChallengeMethodsSupported: []string{"S256"},
			TokenEndpointAuthMethodsSupported: []string{"none"},
		})
	})
	mux.HandleFunc("GET /oauth/sign-in", a.authorize)
	mux.HandleFunc("POST /oauth/exchange", a.exchange)
	a.Server = httptest.NewServer(mux)
	t.Cleanup(a.Close)
	return a
}

func (a *authorizationServer) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != clientID || q.Get("redirect_uri") != callback || q.Get("code_challenge_method") != "S256" {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	code := rand.Text()
	a.mu.Lock()
	a.codes[code] = grant{user: a.user, resource: q.Get("resource"), scope: q.Get("scope"), challenge: q.Get("code_challenge")}
	a.mu.Unlock()
	http.Redirect(w, r, callback+"?"+url.Values{"code": {code}, "state": {q.Get("state")}}.Encode(), http.StatusFound)
}

func (a *authorizationServer) exchange(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	code := a.codes[r.PostFormValue("code")]
	delete(a.codes, r.PostFormValue("code"))
	a.mu.Unlock()
	proof := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	if code.user == "" || base64.RawURLEncoding.EncodeToString(proof[:]) != code.challenge || r.PostFormValue("resource") != code.resource {
		w.WriteHeader(http.StatusBadRequest)
		answer(w, map[string]string{"error": "invalid_grant"})
		return
	}
	answer(w, map[string]any{
		"access_token": a.issue(code.user, code.resource, code.scope, time.Hour), "token_type": "Bearer", "expires_in": 3600,
	})
}

// issue makes a token without a sign-in.
func (a *authorizationServer) issue(user, resource, scope string, life time.Duration) string {
	token := rand.Text()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokens[token] = grant{user: user, resource: resource, scope: scope, expires: time.Now().Add(life)}
	return token
}

func (a *authorizationServer) lookup(token string) (grant, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	found, ok := a.tokens[token]
	return found, ok
}

func answer(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

type account struct{}

// tools serves the tool "read" to those whom an authorization server has signed in.
type tools struct {
	resource string // the address, which is what a token has to be for
	metadata string // the address of the document that names the authorization server
	sessions atomic.Int64
	methods  *fake.Workspace
}

func newTools(t *testing.T, issuer *authorizationServer) *tools {
	t.Helper()
	served := &tools{}
	served.methods = &fake.Workspace{OnRead: func(ctx context.Context, _ *testapi.ReadRequest) (*testapi.ReadResponse, error) {
		owner, _ := ctx.Value(account{}).(string)
		return &testapi.ReadResponse{Owner: owner}, nil
	}}
	srv := connect.NewServer()
	testapiconnect.RegisterWorkspaceHandler(srv, served.methods)
	methods, err := rpc.Bind(srv, func(protoreflect.MethodDescriptor) string { return "read" }, testapiconnect.WorkspaceReadProcedure)
	if err != nil {
		t.Fatal(err)
	}
	server := sdk.NewServer(impl, nil)
	err = mcp.Add(server, methods, map[string]mcp.Tool{"read": {
		Description: "Reads", Output: []string{"owner"},
		Session: func(ctx context.Context, req *sdk.CallToolRequest) context.Context {
			served.sessions.Add(1)
			return context.WithValue(ctx, account{}, req.Extra.TokenInfo.UserID)
		},
	}}, func(_ context.Context, _ string, value any, stack []byte) { t.Errorf("%v\n%s", value, stack) })
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	served.resource, served.metadata = ts.URL+"/mcp", ts.URL+metadata+"/mcp"
	verify := func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		found, ok := issuer.lookup(token)
		if !ok || found.resource != served.resource { // a token for another service is not one for this
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: found.user, Scopes: strings.Fields(found.scope), Expiration: found.expires}, nil
	}
	mux.Handle(metadata+"/mcp", auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource: served.resource, AuthorizationServers: []string{issuer.URL}, ScopesSupported: []string{scope},
	}))
	mux.Handle("/mcp", auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: served.metadata, Scopes: []string{scope},
	})(sdk.NewStreamableHTTPHandler(
		func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{Stateless: true},
	)))
	return served
}

// browser stands for the user, who opens the page and is sent back with a code.
func browser(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, args.URL, http.NoBody)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultTransport.RoundTrip(req) // the redirect goes to the assistant
	if err != nil {
		return nil, err
	}
	_ = res.Body.Close()
	back, err := res.Location()
	if err != nil {
		return nil, errors.New("the page of the authorization server: " + res.Status)
	}
	return &auth.AuthorizationResult{Code: back.Query().Get("code"), State: back.Query().Get("state")}, nil
}

// An assistant that knows only the address of the tools finds out where to sign in,
// does it, and calls as the user who signed in.
func TestAnAssistantSignsIn(t *testing.T) {
	issuer := newAuthorizationServer(t, "ann")
	served := newTools(t, issuer)
	asked := 0
	signIn, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		PreregisteredClient: &oauthex.ClientCredentials{ClientID: clientID},
		RedirectURL:         callback,
		AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			asked++
			return browser(ctx, args)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	session, err := sdk.NewClient(impl, nil).Connect(t.Context(), &sdk.StreamableClientTransport{
		Endpoint: served.resource, MaxRetries: -1, DisableStandaloneSSE: true, OAuthHandler: signIn,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	res, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: "read"})
	if err != nil {
		t.Fatal(err)
	}

	if text := res.Content[0].(*sdk.TextContent).Text; res.IsError || text != `{"owner":"ann"}` {
		t.Errorf("the tool answered %s", text)
	}
	if asked != 1 {
		t.Errorf("the user was asked to sign in %d times", asked)
	}
}

// callWith calls the tool with a token, or with none, as a client that knows nothing of
// the authorization server.
func callWith(t *testing.T, resource, token string) (status int, challenge []string, body string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, resource,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read"}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	all, err := io.ReadAll(res.Body) // the status can come before the tool has run
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, res.Header.Values("WWW-Authenticate"), string(all)
}

// A token that is not for these tools does not reach them, and the refusal says where
// to get one that is.
func TestATokenForSomethingElseIsRefused(t *testing.T) {
	issuer := newAuthorizationServer(t, "ann")
	served, other := newTools(t, issuer), newTools(t, issuer)

	for name, tt := range map[string]struct {
		token  string
		status int
		reason string
	}{
		"none":                    {"", http.StatusUnauthorized, ""},
		"unknown":                 {"unknown", http.StatusUnauthorized, "invalid_token"},
		"for another resource":    {issuer.issue("ann", other.resource, scope, time.Hour), http.StatusUnauthorized, "invalid_token"},
		"for no resource":         {issuer.issue("ann", "", scope, time.Hour), http.StatusUnauthorized, "invalid_token"},
		"expired":                 {issuer.issue("ann", served.resource, scope, -time.Minute), http.StatusUnauthorized, "invalid_token"},
		"without the permission":  {issuer.issue("ann", served.resource, "profile", time.Hour), http.StatusForbidden, "insufficient_scope"},
		"good, to see the others": {issuer.issue("ann", served.resource, scope, time.Hour), http.StatusOK, ""},
	} {
		t.Run(name, func(t *testing.T) {
			sessions, calls := served.sessions.Load(), served.methods.Calls.Load()
			status, challenge, body := callWith(t, served.resource, tt.token)

			if status != tt.status {
				t.Fatalf("answered %d", status)
			}
			if tt.status == http.StatusOK {
				if served.sessions.Load() != sessions+1 || served.methods.Calls.Load() != calls+1 ||
					!strings.Contains(body, `"structuredContent":{"owner":"ann"}`) {
					t.Errorf("the call did not reach the session and the method: %s", body)
				}
				return
			}
			if served.sessions.Load() != sessions || served.methods.Calls.Load() != calls {
				t.Error("the call reached the session or the method")
			}
			challenges, err := oauthex.ParseWWWAuthenticate(challenge)
			if err != nil || len(challenges) != 1 {
				t.Fatalf("challenges %v, %v", challenges, err)
			}
			got := challenges[0]
			if !strings.EqualFold(got.Scheme, "Bearer") || got.Params["error"] != tt.reason ||
				got.Params["scope"] != scope || got.Params["resource_metadata"] != served.metadata {
				t.Errorf("the challenge is %+v", got)
			}
		})
	}
}

// The document that a client reads before it has a token.
func TestTheMetadataNamesTheAuthorizationServer(t *testing.T) {
	issuer := newAuthorizationServer(t, "ann")
	served := newTools(t, issuer)

	document, err := oauthex.GetProtectedResourceMetadata(t.Context(), served.metadata, served.resource, http.DefaultClient)

	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(document.AuthorizationServers, []string{issuer.URL}) || !slices.Equal(document.ScopesSupported, []string{scope}) {
		t.Errorf("the document is %+v", document)
	}
}
