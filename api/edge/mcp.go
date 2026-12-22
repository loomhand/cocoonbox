package edge

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"

	"github.com/projecteru2/core/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/loomhand/cocoonbox/api/auth"
	"github.com/loomhand/cocoonbox/api/credential"
	"github.com/loomhand/cocoonbox/api/machines"
	"github.com/loomhand/cocoonbox/api/mcpwire"
	"github.com/loomhand/cocoonbox/api/oauth"
)

const (
	// MCPPrefix starts every remote-tools path: MCPPrefix + <box id>.
	MCPPrefix = "/cocoonbox.mcp/"

	agentMCPPath     = "/mcp"
	agentIdleTimeout = time.Minute
	jsonRPCServer    = -32000
)

var (
	// errNoBox answers a box its grant does not reach as the resolver answers another user's box.
	errNoBox       = status.Error(codes.NotFound, "no such box for this user (it may have been deleted)")
	errUnreachable = status.Error(codes.Unavailable, "box agent unreachable")
)

// Grants checks the OAuth access tokens of agents.
type Grants interface {
	Authenticate(ctx context.Context, header string) (oauth.Grant, error)
	Challenge(invalid bool) string
}

// route is where one MCP exchange goes and as whom: the caller for the log, the context that ends with its user and credential, and the grant of a share call.
type route struct {
	caller string
	ctx    context.Context
	stop   context.CancelFunc
	ep     machines.Endpoint
	wake   string
	grant  *auth.Grant
	left   func()
}

type boxTransport struct {
	key          string
	transport    *http.Transport
	identityLost func()
}

// RoundTrip reports the box when its agent answers 503, which it does only for want of a valid identity file.
func (t *boxTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.transport.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusServiceUnavailable {
		t.identityLost()
	}
	return resp, err
}

type jsonRPCError struct {
	JSONRPC string        `json:"jsonrpc"`
	ID      any           `json:"id"`
	Error   mcpwire.Error `json:"error"`
}

// MCP proxies MCP Streamable HTTP exchanges to the agent of the caller's box.
type MCP struct {
	resolver Resolver
	authn    *auth.Authenticator
	creds    Credentials
	grants   Grants

	identityLost func(box string)

	mu         sync.Mutex
	transports map[string]*boxTransport
}

// NewMCP builds the MCP proxy that authenticates to agents with box credentials from creds.
func NewMCP(resolver Resolver, authn *auth.Authenticator, creds Credentials) *MCP {
	return &MCP{resolver: resolver, authn: authn, creds: creds, identityLost: func(string) {}, transports: map[string]*boxTransport{}}
}

// OnIdentityLost calls fn with the box of each exchange its agent refuses for want of its identity file.
func (m *MCP) OnIdentityLost(fn func(box string)) {
	m.identityLost = fn
}

// EnableGrants admits an agent's OAuth access token on the boxes its grant created or the user chose for it, and on nothing else.
func (m *MCP) EnableGrants(grants Grants) {
	m.grants = grants
}

func (m *MCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	boxID, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, MCPPrefix), "/")
	rt, err := m.route(r, boxID)
	defer rt.stop()
	defer func() {
		log.WithFunc("edge.MCP.ServeHTTP").Infof(r.Context(), "%s %q user=%s box=%q addr=%s code=%s in %s",
			r.Method, r.URL.Path, rt.caller, boxID, rt.ep.Key, status.Code(err), time.Since(start).Round(time.Millisecond))
	}()
	if err != nil {
		if authorization := r.Header.Get("Authorization"); m.grants != nil && status.Code(err) == codes.Unauthenticated && !sharing(authorization) {
			w.Header().Set("WWW-Authenticate", m.grants.Challenge(authorization != ""))
		}
		writeJSONRPCError(w, err)
		return
	}
	defer rt.left()
	r = r.WithContext(rt.ctx)
	if rt.grant != nil {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go cutOnEnd(ctx, cancel, rt.grant, r.Method == http.MethodGet)
		r = r.WithContext(ctx)
	}
	proxy := &httputil.ReverseProxy{
		Rewrite:       func(pr *httputil.ProxyRequest) { m.rewrite(pr, rt, boxID) },
		Transport:     m.transportFor(boxID, rt.ep),
		FlushInterval: -1,
		ErrorHandler:  func(w http.ResponseWriter, r *http.Request, e error) { err = upstreamError(w, r, e) },
	}
	proxy.ServeHTTP(w, r)
}

// Exchange sends req as the owner to the agent MCP of user's box and hands use the response, no reach, where Call is a reach until use returns; Unavailable when stopped, Unknown when unanswered.
func (m *MCP) Exchange(req *http.Request, user, box string, use func(*http.Response) error) error {
	return m.exchange(req, user, box, false, use)
}

func (m *MCP) Call(req *http.Request, user, box string, use func(*http.Response) error) error {
	return m.exchange(req, user, box, true, use)
}

func (m *MCP) exchange(req *http.Request, user, box string, reach bool, use func(*http.Response) error) error {
	ep, wake, err := m.resolver.Resolve(req.Context(), user, box)
	if err != nil {
		return err
	}
	if reach {
		defer m.resolver.Reached(box)()
	}
	req.URL.Scheme, req.URL.Host, req.URL.Path, req.Host = "http", ep.Key, agentMCPPath, ep.Key
	req.Header.Set(credential.Header, m.creds.Credential(box, wake))
	resp, err := m.transportFor(box, ep).RoundTrip(req)
	if err != nil {
		if req.Context().Err() == nil {
			log.WithFunc("edge.MCP.exchange").Warnf(req.Context(), "send %s to the agent of box %s: %v", req.Method, box, err)
		}
		return status.Error(codes.Unknown, "box agent unreachable")
	}
	defer func() { _ = resp.Body.Close() }()
	return use(resp)
}

// route authorizes one exchange for the bearer's user, or, when no user holds it and it is a share secret, for that share.
func (m *MCP) route(r *http.Request, boxID string) (rt route, err error) {
	rt.ctx, rt.stop = r.Context(), func() {}
	authorization := r.Header.Get("Authorization")
	if m.grants != nil && oauth.IsAccessToken(authorization) {
		return m.grantRoute(r, authorization, boxID)
	}
	owner, caller, err := m.admit(r, &rt, authorization, boxID)
	if err != nil {
		return rt, err
	}
	if caller.User != "" {
		rt.ctx, rt.stop = m.authn.Bind(r.Context(), caller.User, caller.Credential)
	}
	if boxID == "" {
		return rt, status.Error(codes.InvalidArgument, "box id is required: "+MCPPrefix+"<box id>")
	}
	if rt.ep, rt.wake, err = m.resolver.Resolve(rt.ctx, owner, boxID); err == nil {
		rt.left = m.reached(r, boxID)
	}
	return rt, err
}

// admit returns the box owner and the bearer's caller, or admits an unknown share secret into rt as the guest; a provider failure is never tried as a share.
func (m *MCP) admit(r *http.Request, rt *route, authorization, boxID string) (string, auth.Identity, error) {
	caller, err := m.authn.Authenticate(r.Context(), auth.EntryMCP, authorization)
	secret, ok := auth.ShareSecret(authorization)
	if status.Code(err) != codes.Unauthenticated || !ok || boxID == "" {
		rt.caller = caller.User
		return caller.User, caller, err
	}
	if caller, err = m.authn.Guest(r.Context(), auth.EntryMCP, r.Header.Get(auth.HeaderGuestToken)); err != nil {
		return "", caller, err
	}
	grant, err := m.authn.Admit(secret, boxID, caller.User)
	if err != nil {
		return "", caller, err
	}
	rt.grant, rt.caller = &grant, grant.Principal()
	return grant.Owner, caller, nil
}

// reached records an exchange that keeps box up: every one but a GET, whose event stream only watches the box.
func (m *MCP) reached(r *http.Request, box string) func() {
	if r.Method == http.MethodGet {
		return func() {}
	}
	return m.resolver.Reached(box)
}

// grantRoute authorizes one exchange for an access token on a box its grant created or the user chose for it, as the box owner.
func (m *MCP) grantRoute(r *http.Request, authorization, boxID string) (rt route, err error) {
	rt.ctx, rt.stop = r.Context(), func() {}
	g, err := m.grants.Authenticate(r.Context(), authorization)
	switch {
	case errors.Is(err, oauth.ErrInvalidToken):
		return rt, status.Error(codes.Unauthenticated, "invalid access token")
	case err != nil:
		log.WithFunc("edge.MCP.grantRoute").Error(r.Context(), err, "check access token")
		return rt, status.Error(codes.Unavailable, "checking the access token failed")
	}
	rt.caller = g.User + " grant=" + g.ID
	rt.ctx, rt.stop = m.authn.Bind(r.Context(), g.User, g.ID)
	if boxID == "" {
		return rt, status.Error(codes.InvalidArgument, "box id is required: "+MCPPrefix+"<box id>")
	}
	if !g.Reaches(boxID) {
		return rt, errNoBox
	}
	if rt.ep, rt.wake, err = m.resolver.Resolve(rt.ctx, g.User, boxID); err == nil {
		rt.left = m.reached(r, boxID)
	}
	return rt, err
}

// transportFor returns boxID's h2c transport, replacing it when the box's endpoint moved.
func (m *MCP) transportFor(boxID string, ep machines.Endpoint) http.RoundTripper {
	m.mu.Lock()
	defer m.mu.Unlock()
	if bt := m.transports[boxID]; bt != nil {
		if bt.key == ep.Key {
			return bt
		}
		bt.transport.CloseIdleConnections()
	}
	t := newH2CTransport(func(ctx context.Context, _, _ string) (net.Conn, error) { return ep.Dial(ctx) })
	bt := &boxTransport{key: ep.Key, transport: t, identityLost: func() { m.identityLost(boxID) }}
	m.transports[boxID] = bt
	return bt
}

func (m *MCP) rewrite(pr *httputil.ProxyRequest, rt route, box string) {
	pr.Out.URL.Scheme = "http"
	pr.Out.URL.Host = rt.ep.Key
	pr.Out.URL.Path = agentMCPPath
	pr.Out.URL.RawPath = ""
	pr.Out.Host = pr.Out.URL.Host
	pr.Out.Header.Del("Authorization")
	pr.Out.Header.Del(auth.HeaderGuestToken)
	if rt.grant != nil {
		pr.Out.Header.Set(credential.Header, m.creds.ShareCredential(box, rt.wake, rt.grant.Principal()))
	} else {
		pr.Out.Header.Set(credential.Header, m.creds.Credential(box, rt.wake))
	}
}

// cutOnEnd cancels a share's exchange when the share ends, and a server stream (GET) also when write switches, so the client reconnects with the new mode.
func cutOnEnd(ctx context.Context, cancel context.CancelFunc, g *auth.Grant, stream bool) {
	var moded <-chan struct{}
	if stream {
		moded = g.Moded
	}
	select {
	case <-g.Cut:
	case <-moded:
	case <-ctx.Done():
	}
	cancel()
}

// sharing reports whether an Authorization header carries a share secret.
func sharing(authorization string) bool {
	_, ok := auth.ShareSecret(authorization)
	return ok
}

func upstreamError(w http.ResponseWriter, r *http.Request, err error) error {
	if r.Context().Err() == nil {
		log.WithFunc("edge.upstreamError").Warnf(r.Context(), "proxy %s to box agent: %v", r.URL.Path, err)
	}
	writeJSONRPCError(w, errUnreachable)
	return errUnreachable
}

func newH2CTransport(dial func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Transport {
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	return &http.Transport{
		Protocols:       &protocols,
		DialContext:     dial,
		IdleConnTimeout: agentIdleTimeout,
	}
}

func writeJSONRPCError(w http.ResponseWriter, err error) {
	body := jsonRPCError{JSONRPC: mcpwire.Version, Error: mcpwire.Error{Code: jsonRPCServer, Message: status.Convert(err).Message()}}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus(status.Code(err)))
	_ = json.MarshalWrite(w, body)
}

func httpStatus(code codes.Code) int {
	switch code {
	case codes.Unauthenticated:
		return http.StatusUnauthorized
	case codes.PermissionDenied:
		return http.StatusForbidden
	case codes.NotFound:
		return http.StatusNotFound
	case codes.InvalidArgument:
		return http.StatusBadRequest
	case codes.Unavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusBadGateway
	}
}
