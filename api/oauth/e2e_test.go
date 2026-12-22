package oauth_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/loomhand/cocoonbox/api/account"
	"github.com/loomhand/cocoonbox/api/auth"
	"github.com/loomhand/cocoonbox/api/boxes"
	"github.com/loomhand/cocoonbox/api/cluster/clustertest"
	"github.com/loomhand/cocoonbox/api/connect"
	"github.com/loomhand/cocoonbox/api/connect/connecttest"
	"github.com/loomhand/cocoonbox/api/console"
	"github.com/loomhand/cocoonbox/api/controlmcp"
	"github.com/loomhand/cocoonbox/api/edge"
	controlv1 "github.com/loomhand/cocoonbox/api/gen/cocoonbox/control/v1"
	"github.com/loomhand/cocoonbox/api/machines"
	"github.com/loomhand/cocoonbox/api/migrate"
	"github.com/loomhand/cocoonbox/api/oauth"
	"github.com/loomhand/cocoonbox/api/users"
	"github.com/loomhand/cocoonbox/api/users/userstest"
	"github.com/loomhand/cocoonbox/api/utils"
)

const (
	alicePassword = "alice-password"
	callback      = "http://127.0.0.1/callback"
)

func TestAgentGetsAGrantThroughConsentAndActsOnlyOnItsOwnBoxes(t *testing.T) {
	e := newEnv(t)
	resp := e.rpc(t, controlmcp.Path, "", "", "tools/list", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %d, want 401", resp.StatusCode)
	}
	challenge := resp.Header.Get("WWW-Authenticate")
	if !strings.Contains(challenge, `resource_metadata="`+e.srv.URL+`/.well-known/oauth-protected-resource/cocoonbox.mcp"`) || !strings.Contains(challenge, `scope="boxes connect"`) {
		t.Fatalf("challenge = %q", challenge)
	}
	var prm map[string]any
	e.getJSON(t, "/.well-known/oauth-protected-resource/cocoonbox.mcp/control", &prm)
	if prm["resource"] != e.resource || e.resource != e.srv.URL+"/cocoonbox.mcp" || fmt.Sprint(prm["scopes_supported"]) != "[boxes connect]" {
		t.Errorf("protected resource = %v", prm["resource"])
	}
	var asm map[string]any
	e.getJSON(t, oauth.ServerMetadataPath, &asm)
	if asm["issuer"] != e.srv.URL || asm["client_id_metadata_document_supported"] != true || fmt.Sprint(asm["code_challenge_methods_supported"]) != "[S256]" || fmt.Sprint(asm["protected_resources"]) != "["+e.resource+"]" ||
		fmt.Sprint(asm["scopes_supported"]) != "[boxes connect]" {
		t.Errorf("server metadata = %v", asm)
	}

	clientID := e.register(t, "Test Agent")
	access, refresh := e.authorize(t, clientID, oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 7})

	if list := e.boxNames(t, access); len(list) != 0 {
		t.Fatalf("a fresh grant sees %v, want none of the user's boxes", list)
	}
	if text := e.toolError(t, access, "box_ensure", map[string]any{}); !strings.Contains(text, "created no box") {
		t.Errorf("ensure without a box: %q", text)
	}
	if text := e.toolError(t, access, "box_status", map[string]any{"box": "main"}); !strings.Contains(text, `no box "main"`) {
		t.Errorf("status of the user's own box: %q", text)
	}
	if text := e.toolError(t, access, "box_delete", map[string]any{"box": "main", "confirm": true}); !strings.Contains(text, `no box "main"`) {
		t.Errorf("delete of the user's own box: %q", text)
	}
	if u, _ := e.users.Get(e.alice); u.MaxBoxes != 1 {
		t.Fatalf("alice may have %d boxes, want the default 1, which main uses", u.MaxBoxes)
	}
	e.call(t, access, "box_create", map[string]any{"name": "agent-one"})
	if text := e.toolError(t, access, "box_create", map[string]any{"name": "agent-two"}); !strings.Contains(text, "keep 1 box at most") {
		t.Errorf("create past max boxes: %q", text)
	}
	if list := e.boxNames(t, access); !slices.Equal(list, []string{"agent-one"}) {
		t.Errorf("grant sees %v, want its own box", list)
	}
	if list := e.boxNames(t, e.userToken); !slices.Equal(list, []string{"main", "agent-one"}) {
		t.Errorf("the user token sees %v, want every box", list)
	}
	if _, err := e.authn.Authenticate(t.Context(), auth.EntryGRPC, "Bearer "+access); err == nil {
		t.Error("the user authenticator admits an access token, so gRPC, the box MCP and Connect would take it")
	}

	newAccess, newRefresh, _ := e.token(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}})
	if newRefresh == refresh || newAccess == access {
		t.Fatal("refresh did not rotate")
	}
	if list := e.boxNames(t, newAccess); !slices.Equal(list, []string{"agent-one"}) {
		t.Errorf("after refresh the grant sees %v", list)
	}
	grants := e.grants(t)
	if !oauth.IsGrant(grants[0].ID) || oauth.IsGrant(utils.HashHex(access)) || oauth.IsGrant("mcp:"+grants[0].ID) {
		t.Errorf("IsGrant names %s a grant id, and not an access token's sha256 or another source's credential", grants[0].ID)
	}
	life := lifetime(e.users, e.alice, grants[0].ID)
	conn, err := pgx.Connect(t.Context(), e.dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(t.Context(), "UPDATE oauth_tokens SET spent_at = spent_at - interval '1 minute' WHERE spent"); err != nil {
		t.Fatalf("age the spent token: %v", err)
	}
	if code, body := e.tokenError(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}}); code != http.StatusBadRequest || !strings.Contains(body, "invalid_grant") || life.Err() == nil {
		t.Fatalf("replayed refresh token: %d %s; the grant's calls' lifetime %v", code, body, life.Err())
	}
	if resp := e.rpc(t, controlmcp.Path, newAccess, "", "tools/list", nil); resp.StatusCode != http.StatusUnauthorized || !strings.Contains(resp.Header.Get("WWW-Authenticate"), "invalid_token") {
		t.Errorf("after a replay the grant still works: %d", resp.StatusCode)
	}
	if list := e.boxNames(t, e.userToken); !slices.Equal(list, []string{"main", "agent-one"}) {
		t.Errorf("a revoked grant's box left the user: %v", list)
	}
}

func TestConsoleListsAcknowledgesAndRevokesGrants(t *testing.T) {
	e := newEnv(t)
	clientID := e.register(t, "Listed Agent")
	access, _ := e.authorize(t, clientID, oauth.Caps{MaxBoxes: 2, MaxRunning: 1, Days: 30})
	e.call(t, access, "box_create", map[string]any{"name": "made"})

	grants := e.grants(t)
	if len(grants) != 1 || grants[0].ClientName != "Listed Agent" || grants[0].Seen || len(grants[0].Boxes) != 1 || grants[0].ClientHost != "" {
		t.Fatalf("grants = %+v", grants)
	}
	if grants[0].ExpiresAt.Sub(grants[0].CreatedAt).Round(time.Hour) != 30*24*time.Hour {
		t.Errorf("grant lasts %s, want 30 days", grants[0].ExpiresAt.Sub(grants[0].CreatedAt))
	}
	e.console(t, http.MethodPost, "agents/seen", map[string]any{}, nil)
	grants = e.grants(t)
	if !grants[0].Seen {
		t.Error("seen did not stick")
	}
	life := lifetime(e.users, e.alice, grants[0].ID)
	e.console(t, http.MethodDelete, "agents/"+grants[0].ID, map[string]any{}, nil)
	if resp := e.rpc(t, controlmcp.Path, access, "", "tools/list", nil); resp.StatusCode != http.StatusUnauthorized || life.Err() == nil {
		t.Errorf("a revoked grant answers %d, want 401; its calls' lifetime %v", resp.StatusCode, life.Err())
	}
}

func TestTokenEndpointRefusesABadRedemption(t *testing.T) {
	e := newEnv(t)
	clientID := e.register(t, "Agent")
	other := e.register(t, "Other")
	tests := []struct {
		name   string
		mutate func(v url.Values)
	}{
		{"wrong verifier", func(v url.Values) { v.Set("code_verifier", strings.Repeat("x", 43)) }},
		{"another client", func(v url.Values) { v.Set("client_id", other) }},
		{"another redirect", func(v url.Values) { v.Set("redirect_uri", "http://127.0.0.1:9/other") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, verifier, redirect := e.code(t, clientID, oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 1})
			v := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}, "redirect_uri": {redirect}, "code_verifier": {verifier}}
			bad := v.Clone()
			tt.mutate(bad)
			if st, body := e.tokenError(t, bad); st != http.StatusBadRequest || !strings.Contains(body, "invalid_grant") {
				t.Errorf("%d %s, want invalid_grant", st, body)
			}
			if st, body := e.tokenError(t, v); st != http.StatusBadRequest || !strings.Contains(body, "invalid_grant") {
				t.Errorf("the right redemption after a refused one: %d %s, want invalid_grant", st, body)
			}
		})
	}
	code, verifier, redirect := e.code(t, clientID, oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 1})
	v := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}, "redirect_uri": {redirect}, "code_verifier": {verifier}}
	e.token(t, v)
	if st, body := e.tokenError(t, v); st != http.StatusBadRequest || !strings.Contains(body, "invalid_grant") {
		t.Errorf("a code redeemed twice: %d %s", st, body)
	}
}

func TestAuthorizeRefusesUntrustedRequests(t *testing.T) {
	e := newEnv(t)
	clientID := e.register(t, "Agent")
	base := func() url.Values {
		q := authorizeQuery(clientID, strings.Repeat("v", 43), "boxes")
		q.Set("resource", e.resource)
		return q
	}
	tests := []struct {
		name     string
		mutate   func(q url.Values)
		redirect bool
	}{
		{"forged client id", func(q url.Values) { q.Set("client_id", clientID+"x") }, false},
		{"unregistered redirect", func(q url.Values) { q.Set("redirect_uri", "https://evil.example/cb") }, false},
		{"plain PKCE", func(q url.Values) { q.Set("code_challenge_method", "plain") }, true},
		{"another scope", func(q url.Values) { q.Set("scope", "boxes keys") }, true},
		{"connect without boxes", func(q url.Values) { q.Set("scope", "connect") }, true},
		{"another resource", func(q url.Values) { q.Set("resource", e.srv.URL+"/cocoonbox.mcpx") }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := base()
			tt.mutate(q)
			st, body := e.consoleStatus(t, http.MethodPost, "oauth/check", map[string]any{"query": q.Encode()})
			var refusal struct {
				Redirect string `json:"redirect"`
			}
			_ = json.Unmarshal([]byte(body), &refusal)
			if st != http.StatusBadRequest || (refusal.Redirect != "") != tt.redirect {
				t.Errorf("%d %s, want 400 with redirect %t", st, body, tt.redirect)
			}
			if tt.redirect && (!strings.Contains(refusal.Redirect, "state=st") || !strings.HasPrefix(refusal.Redirect, "http://127.0.0.1/callback?")) {
				t.Errorf("redirect = %q", refusal.Redirect)
			}
		})
	}
}

func TestDenyAndRevocationEndTheFlow(t *testing.T) {
	e := newEnv(t)
	clientID := e.register(t, "Agent")
	q := authorizeQuery(clientID, strings.Repeat("v", 43), "boxes")
	var denied struct {
		Redirect string `json:"redirect"`
	}
	e.console(t, http.MethodPost, "oauth/deny", map[string]any{"query": q.Encode()}, &denied)
	if u, err := url.Parse(denied.Redirect); err != nil || u.Query().Get("error") != "access_denied" || u.Query().Get("state") != "st" || u.Query().Get("code") != "" {
		t.Errorf("deny redirect = %q", denied.Redirect)
	}
	access, refresh := e.authorize(t, clientID, oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 1})
	grants := e.grants(t)
	life := lifetime(e.users, e.alice, grants[0].ID)
	if resp := e.post(t, oauth.RevokePath, "application/x-www-form-urlencoded", url.Values{"token": {refresh}, "client_id": {clientID}}.Encode()); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}
	if resp := e.rpc(t, controlmcp.Path, access, "", "tools/list", nil); resp.StatusCode != http.StatusUnauthorized || life.Err() == nil {
		t.Errorf("after revocation the access token answers %d; its calls' lifetime %v", resp.StatusCode, life.Err())
	}
}

func TestSigningOutEverywhereEndsEverySignInAndKeepsTheBoxes(t *testing.T) {
	e := newEnv(t)
	first, _ := e.authorize(t, e.register(t, "First Agent"), oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 7})
	second, _ := e.authorize(t, e.register(t, "Second Agent"), oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 7})
	e.call(t, first, "box_create", map[string]any{"name": "agent-one"})
	device, err := e.users.IssueDevice(t.Context(), e.alice, oauth.CLIClient, "laptop")
	if err != nil {
		t.Fatalf("IssueDevice: %v", err)
	}
	life := lifetime(e.users, e.alice, "")
	if code, body := e.consoleStatus(t, http.MethodPost, "me/sign-out-everywhere", map[string]any{}); code != http.StatusNoContent {
		t.Fatalf("sign out everywhere = %d %s", code, body)
	}
	for name, token := range map[string]string{"the first agent": first, "the second agent": second} {
		if resp := e.rpc(t, controlmcp.Path, token, "", "tools/list", nil); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s answers %d after signing out everywhere, want 401", name, resp.StatusCode)
		}
	}
	for name, token := range map[string]string{"the personal token": e.userToken, "the device token": device} {
		if _, err := e.authn.Authenticate(t.Context(), auth.EntryGRPC, "Bearer "+token); err == nil {
			t.Errorf("%s still authenticates", name)
		}
	}
	if life.Err() == nil {
		t.Error("the user's open calls outlived signing out everywhere")
	}
	conn, err := pgx.Connect(t.Context(), e.dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(t.Context()) }()
	var sessions, devices, grants int
	var token *string
	err = conn.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM sessions WHERE user_id = $1), (SELECT count(*) FROM user_tokens WHERE user_id = $1),
		(SELECT count(*) FROM oauth_grants WHERE user_id = $1), (SELECT token_sha256 FROM users WHERE id = $1)`, e.alice).Scan(&sessions, &devices, &grants, &token)
	if err != nil || sessions+devices+grants != 0 || token != nil {
		t.Errorf("after signing out everywhere: %d sessions, %d device tokens, %d grants, personal token %v, %v", sessions, devices, grants, token, err)
	}
	if !slices.ContainsFunc(e.users.Boxes(e.alice), func(b users.Box) bool { return b.Name == "agent-one" }) {
		t.Errorf("an agent's box left the user: %+v", e.users.Boxes(e.alice))
	}
}

func TestAGrantRevokedWhileItsBoxWakesEndsTheExchange(t *testing.T) {
	e := newEnv(t)
	access, _ := e.authorize(t, e.register(t, "Agent"), oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 1})
	var made struct {
		BoxID string `json:"box_id"`
	}
	if err := json.Unmarshal(e.call(t, access, "box_create", map[string]any{"name": "agent-one"}), &made); err != nil {
		t.Fatalf("box_create: %v", err)
	}
	grants := e.grants(t)
	e.waking.slow.Store(true)
	answered := make(chan int, 1)
	go func() {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, e.srv.URL+edge.MCPPrefix+made.BoxID, nil)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Authorization", "Bearer "+access)
		resp, err := e.client.Do(req)
		if err != nil {
			answered <- 0
			return
		}
		_ = resp.Body.Close()
		answered <- resp.StatusCode
	}()
	<-e.waking.entered
	e.console(t, http.MethodDelete, "agents/"+grants[0].ID, map[string]any{}, nil)
	select {
	case code := <-answered:
		if code == http.StatusOK {
			t.Errorf("a grant revoked while its box woke got its stream: %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the exchange of a revoked grant waited out its box's wake")
	}
}

func TestAGrantDrivesOnlyItsOwnBoxesThroughTheBoxMCP(t *testing.T) {
	e := newEnv(t)
	access, _ := e.authorize(t, e.register(t, "Agent"), oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 1})
	var made struct {
		BoxID string `json:"box_id"`
	}
	if err := json.Unmarshal(e.call(t, access, "box_create", map[string]any{"name": "agent-one"}), &made); err != nil {
		t.Fatalf("box_create: %v", err)
	}
	main := e.users.Boxes(e.alice)[0].ID
	tests := []struct {
		name  string
		token string
		box   string
		want  int
	}{
		{"the grant on its box", access, made.BoxID, http.StatusOK},
		{"the grant on the user's box", access, main, http.StatusNotFound},
		{"the user on the user's box", e.userToken, main, http.StatusOK},
		{"a bad access token", oauth.AccessPrefix + "00", made.BoxID, http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := e.rpc(t, edge.MCPPrefix+tt.box, tt.token, "", "ping", nil)
			if resp.StatusCode != tt.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.want)
			}
			switch tt.want {
			case http.StatusOK:
				if got := resp.Header.Get("X-Seen-Credential"); got != "cred:"+tt.box || resp.Header.Get("X-Seen-Authorization") != "" {
					t.Errorf("the agent saw credential %q and authorization %q", got, resp.Header.Get("X-Seen-Authorization"))
				}
			case http.StatusUnauthorized:
				if !strings.Contains(resp.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
					t.Errorf("challenge = %q", resp.Header.Get("WWW-Authenticate"))
				}
			}
		})
	}
	var prm map[string]any
	e.getJSON(t, "/.well-known/oauth-protected-resource/cocoonbox.mcp/"+made.BoxID, &prm)
	if prm["resource"] != e.resource {
		t.Errorf("box resource metadata = %v", prm)
	}
}

func TestAGrantReachesTheBoxesTheUserChoseAndNoOther(t *testing.T) {
	e := newEnv(t)
	if _, err := e.users.Update(t.Context(), e.alice, users.Settings{MaxBoxesCap: new(2), MaxBoxes: new(2)}); err != nil {
		t.Fatalf("raise max boxes: %v", err)
	}
	work, err := e.users.AddBox(t.Context(), users.Box{ID: "cb-work00000000", Owner: e.alice, Name: "work"})
	if err != nil {
		t.Fatalf("add box: %v", err)
	}
	bob, err := e.users.Create(t.Context(), users.NewUser{Name: "bob", Password: alicePassword})
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}
	main, bobs := e.users.Boxes(e.alice)[0].ID, e.users.Boxes(bob.ID)[0].ID
	access, _ := e.authorize(t, e.register(t, "Agent"), oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 1}, main, bobs)
	grant := e.grants(t)[0]
	if !slices.Equal(grant.Chosen, []string{main}) {
		t.Fatalf("chosen = %v, want only the user's own box %s", grant.Chosen, main)
	}

	if list := e.boxNames(t, access); !slices.Equal(list, []string{"main"}) {
		t.Errorf("the grant sees %v, want its chosen box", list)
	}
	if text := e.toolError(t, access, "box_status", map[string]any{"box": "work"}); !strings.Contains(text, `no box "work"`) {
		t.Errorf("status of an unchosen box: %q", text)
	}
	if text := e.toolError(t, access, "box_delete", map[string]any{"box": "main", "confirm": true}); text != "This client may delete only the boxes it created." {
		t.Errorf("delete of a chosen box: %q", text)
	}
	var ensured struct {
		BoxID string `json:"box_id"`
	}
	if err := json.Unmarshal(e.call(t, access, "box_ensure", map[string]any{}), &ensured); err != nil || ensured.BoxID != main {
		t.Errorf("ensure without a box woke %q, want the chosen box: %v", ensured.BoxID, err)
	}
	var made struct {
		BoxID string `json:"box_id"`
	}
	if err := json.Unmarshal(e.call(t, access, "box_create", map[string]any{"name": "agent-one"}), &made); err != nil {
		t.Fatalf("box_create past a chosen box on max boxes 1: %v", err)
	}
	if list := e.boxNames(t, access); !slices.Equal(list, []string{"main", "agent-one"}) {
		t.Errorf("the grant sees %v, want its chosen and its created box", list)
	}
	if i := slices.IndexFunc(e.users.Boxes(e.alice), func(b users.Box) bool { return b.ID == main }); e.users.Boxes(e.alice)[i].Agent {
		t.Error("a chosen box became an agent box, so it would lose its owner credentials and hibernate as one")
	}

	for _, tt := range []struct {
		name  string
		token string
		box   string
		want  int
	}{
		{"the grant on its chosen box", access, main, http.StatusOK},
		{"the grant on its created box", access, made.BoxID, http.StatusOK},
		{"the grant on an unchosen box", access, work.ID, http.StatusNotFound},
		{"the grant on another user's box", access, bobs, http.StatusNotFound},
		{"the user on an unchosen box", e.userToken, work.ID, http.StatusOK},
	} {
		if resp := e.rpc(t, edge.MCPPrefix+tt.box, tt.token, "", "ping", nil); resp.StatusCode != tt.want {
			t.Errorf("box MCP, %s: %d, want %d", tt.name, resp.StatusCode, tt.want)
		}
	}

	for _, tt := range []struct {
		name  string
		token string
		args  map[string]any
		fails bool
		want  string
	}{
		{"the grant's default box", access, map[string]any{"command": "id"}, false, "cred:" + main},
		{"the grant's created box", access, map[string]any{"command": "id", "box": "agent-one"}, false, "cred:" + made.BoxID},
		{"an unchosen box", access, map[string]any{"command": "id", "box": "work"}, true, `You have no box "work"; box_list lists your boxes.`},
		{"another user's box", access, map[string]any{"command": "id", "box": bobs}, true, `You have no box "` + bobs + `"; box_list lists your boxes.`},
		{"the user's named box", e.userToken, map[string]any{"command": "id", "box": "work"}, false, "cred:" + work.ID},
		{"the user's default box", e.userToken, map[string]any{"command": "id"}, false, "cred:" + main},
	} {
		fails, text := e.rootTool(t, tt.token, "s1", "shell", tt.args)
		if fails != tt.fails || !strings.HasPrefix(text, tt.want) {
			t.Errorf("unified, %s: %v %q, want %v %q", tt.name, fails, text, tt.fails, tt.want)
		}
		if !fails && strings.Contains(text, `"box"`) {
			t.Errorf("unified, %s: the agent got the box argument: %s", tt.name, text)
		}
	}

	e.console(t, http.MethodPut, "agents/"+grant.ID+"/boxes", map[string]any{"boxes": []string{work.ID}}, nil)
	if list := e.boxNames(t, access); !slices.Equal(list, []string{"work", "agent-one"}) {
		t.Errorf("after the change the grant sees %v", list)
	}
	if resp := e.rpc(t, edge.MCPPrefix+main, access, "", "ping", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("box MCP of a box no longer chosen: %d", resp.StatusCode)
	}
	if fails, text := e.rootTool(t, access, "s1", "shell", map[string]any{"command": "id"}); fails || !strings.HasPrefix(text, "cred:"+work.ID) {
		t.Errorf("unified default after the change: %v %q", fails, text)
	}
	if code, _ := e.consoleStatus(t, http.MethodPut, "agents/oag_missing/boxes", map[string]any{"boxes": []string{}}); code != http.StatusNotFound {
		t.Errorf("choosing for an unknown grant: %d", code)
	}
}

func TestAGrantKeepsOneAgentSessionAcrossClientSessionsUntilItEnds(t *testing.T) {
	e := newEnv(t)
	main := e.users.Boxes(e.alice)[0].ID
	access, _ := e.authorize(t, e.register(t, "Agent"), oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 1}, main)
	for i := range 3 {
		if fails, text := e.rootTool(t, access, fmt.Sprint("grant-", i), "shell", map[string]any{"command": "id"}); fails || !strings.HasPrefix(text, "cred:"+main) {
			t.Fatalf("call %d in a new client session: %v %q", i, fails, text)
		}
	}
	if seen := e.seen.list(); !slices.Equal(seen, []string{"initialize"}) {
		t.Fatalf("three client sessions of a grant: the agent saw %v, want one initialize", seen)
	}
	e.console(t, http.MethodDelete, "agents/"+e.grants(t)[0].ID, map[string]any{}, nil)
	clustertest.WaitFor(t, "the shared agent session closes", func() bool { return slices.Contains(e.seen.list(), "DELETE agent-session") })
	if seen := e.seen.list(); !slices.Equal(seen, []string{"initialize", "DELETE agent-session"}) {
		t.Fatalf("after the revoke the agent saw %v, want the shared session closed", seen)
	}
	for i := range 2 {
		e.rootTool(t, e.userToken, fmt.Sprint("user-", i), "shell", map[string]any{"command": "id"})
	}
	if n := len(slices.DeleteFunc(e.seen.list(), func(m string) bool { return m != "initialize" })); n != 3 {
		t.Fatalf("two client sessions of the user token opened %d agent sessions in all, want 1 + 2", n)
	}
}

func TestSigningInAgainShowsAndReplacesTheChosenBoxes(t *testing.T) {
	e := newEnv(t)
	clientID := e.register(t, "Agent")
	main := e.users.Boxes(e.alice)[0].ID
	e.authorize(t, clientID, oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 1}, main)
	q := authorizeQuery(clientID, strings.Repeat("v", 43), "")
	var consent struct {
		oauth.Consent
		Boxes []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"boxes"`
	}
	e.console(t, http.MethodPost, "oauth/check", map[string]any{"query": q.Encode()}, &consent)
	if !consent.Existing || !slices.Equal(consent.Chosen, []string{main}) || len(consent.Boxes) != 1 || consent.Boxes[0].ID != main {
		t.Fatalf("consent = %+v, want the renewal to show the chosen box among the user's boxes", consent)
	}
	access, _ := e.authorize(t, clientID, oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 1})
	if grants := e.grants(t); len(grants) != 1 || len(grants[0].Chosen) != 0 {
		t.Fatalf("grants = %+v, want the renewal to drop the chosen box", grants)
	}
	if resp := e.rpc(t, edge.MCPPrefix+main, access, "", "ping", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("box MCP of the dropped box: %d", resp.StatusCode)
	}
}

func TestSigningInAgainRenewsTheClientsGrant(t *testing.T) {
	e := newEnv(t)
	clientID := e.register(t, "Agent")
	first, _ := e.authorize(t, clientID, oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 1})
	e.call(t, first, "box_create", map[string]any{"name": "agent-one"})
	q := authorizeQuery(clientID, strings.Repeat("v", 43), "")
	var consent oauth.Consent
	e.console(t, http.MethodPost, "oauth/check", map[string]any{"query": q.Encode()}, &consent)
	if !consent.Existing {
		t.Error("the consent page does not say the client already has access")
	}
	second, _ := e.authorize(t, clientID, oauth.Caps{MaxBoxes: 2, MaxRunning: 1, Days: 7})
	if list := e.boxNames(t, second); !slices.Equal(list, []string{"agent-one"}) {
		t.Errorf("the second sign-in sees %v, want the grant's box", list)
	}
	if list := e.boxNames(t, first); !slices.Equal(list, []string{"agent-one"}) {
		t.Errorf("the first sign-in's token sees %v after the renewal", list)
	}
	grants := e.grants(t)
	if len(grants) != 1 || grants[0].MaxBoxes != 2 {
		t.Errorf("grants = %+v, want one renewed to 2 boxes", grants)
	}
}

func TestDisabledUserLosesItsGrants(t *testing.T) {
	e := newEnv(t)
	access, _ := e.authorize(t, e.register(t, "Agent"), oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 1})
	if _, err := e.users.Update(t.Context(), e.alice, users.Settings{Disabled: new(true)}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if resp := e.rpc(t, controlmcp.Path, access, "", "tools/list", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a disabled user's grant answers %d", resp.StatusCode)
	}
}

func TestAConnectGrantGetsTheToolsOfEveryActiveAccount(t *testing.T) {
	e := newEnv(t)
	vendor := e.enableConnect(t)
	clientID := e.register(t, "Agent")
	main := e.users.Boxes(e.alice)[0].ID

	consent := e.connectConsent(t, authorizeQuery(clientID, strings.Repeat("v", 43), "boxes connect"))
	if !consent.Connect || consent.Existing || fmt.Sprint(consent.Connectors) != "[{mock mock } {other other }]" {
		t.Fatalf("consent = %+v, want alice's active accounts named", consent)
	}
	if boxesOnly := e.connectConsent(t, authorizeQuery(clientID, strings.Repeat("v", 43), "boxes")); boxesOnly.Connect || len(boxesOnly.Connectors) != 0 {
		t.Errorf("a request without the connect scope names %+v", boxesOnly)
	}

	access, refresh, scope := e.connectGrant(t, clientID, "boxes connect", []string{main})
	if scope != "boxes connect" {
		t.Errorf("token scope = %q", scope)
	}
	if renewal := e.connectConsent(t, authorizeQuery(clientID, strings.Repeat("v", 43), "boxes connect")); !renewal.Existing {
		t.Errorf("renewal consent = %+v, want the existing grant", renewal)
	}
	tools := e.rootTools(t, access)
	for name, want := range map[string]bool{"mock_list_items": true, "other_list_items": true, "stale_list_items": false, "theirs_list_items": false} {
		if _, ok := tools[name]; ok != want {
			t.Errorf("grant lists %s = %t, want %t: %v", name, ok, want, slices.Sorted(maps.Keys(tools)))
		}
	}
	if !strings.Contains(tools["mock_create_item"], `"destructiveHint":true`) || !strings.Contains(tools["mock_list_items"], `"readOnlyHint":true`) {
		t.Errorf("annotations = %v", tools)
	}
	ops := e.boxOps()
	if isError, text := e.rootTool(t, access, "", "mock_create_item", map[string]any{"title": "x"}); isError || text != "create_item done" {
		t.Errorf("account call = %t %q", isError, text)
	}
	if _, _, calls := vendor.Snapshot(); len(calls) != 1 || calls[0].Tool != "create_item" {
		t.Errorf("vendor calls = %+v", calls)
	}
	if e.boxOps() != ops || len(e.seen.list()) != 0 {
		t.Errorf("the account call woke a box: %d ops, agent saw %v", e.boxOps()-ops, e.seen.list())
	}
	resp := e.post(t, oauth.TokenPath, "application/x-www-form-urlencoded", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}}.Encode())
	var refreshed struct {
		Scope string `json:"scope"`
	}
	if resp.StatusCode != http.StatusOK || json.UnmarshalRead(resp.Body, &refreshed) != nil || refreshed.Scope != "boxes connect" {
		t.Errorf("refresh: %d scope %q", resp.StatusCode, refreshed.Scope)
	}

	plain, _, plainScope := e.connectGrant(t, e.register(t, "Plain Agent"), "boxes", nil)
	if names := slices.Collect(maps.Keys(e.rootTools(t, plain))); plainScope != "boxes" || slices.Contains(names, "mock_list_items") {
		t.Errorf("a grant without the connect scope: scope %q, tools %v", plainScope, names)
	}
	if names := slices.Collect(maps.Keys(e.rootTools(t, e.userToken))); slices.Contains(names, "mock_list_items") {
		t.Errorf("the user token on the unified MCP lists %v, want no account tools", names)
	}
	if st, _ := e.door(t, access); st != http.StatusUnauthorized {
		t.Errorf("the mode B door answers an access token with %d, want 401", st)
	}
	if st, body := e.door(t, e.userToken); st != http.StatusOK || !strings.Contains(body, "mock_list_items") || !strings.Contains(body, "other_list_items") {
		t.Errorf("the mode B door for the user token: %d %s", st, body)
	}
}

func TestAReApprovalWithoutTheConnectScopeDropsTheAccounts(t *testing.T) {
	e := newEnv(t)
	e.enableConnect(t)
	clientID := e.register(t, "Agent")
	first, _, _ := e.connectGrant(t, clientID, "boxes connect", nil)
	if _, ok := e.rootTools(t, first)["mock_list_items"]; !ok {
		t.Fatal("the connect grant does not list the account's tools")
	}
	second, _, scope := e.connectGrant(t, clientID, "boxes", nil)
	if scope != "boxes" {
		t.Errorf("re-approval scope = %q", scope)
	}
	for name, token := range map[string]string{"the first token": first, "the new token": second} {
		if _, ok := e.rootTools(t, token)["mock_list_items"]; ok {
			t.Errorf("%s still lists the account's tools after a re-approval without connect", name)
		}
	}
	if grants := e.grants(t); len(grants) != 1 {
		t.Errorf("grants = %+v, want the one renewed", grants)
	}
}

func TestAServerWithoutConnectNeitherAsksForNorGrantsAccounts(t *testing.T) {
	e := newEnv(t)
	clientID := e.register(t, "Agent")
	if consent := e.connectConsent(t, authorizeQuery(clientID, strings.Repeat("v", 43), "boxes connect")); consent.Connect || len(consent.Connectors) != 0 {
		t.Errorf("consent without Connect = %+v, want no accounts asked for", consent)
	}
	access, _, scope := e.connectGrant(t, clientID, "boxes connect", nil)
	if scope != "boxes" {
		t.Errorf("token scope without Connect = %q, want boxes", scope)
	}
	e.enableConnect(t)
	if _, ok := e.rootTools(t, access)["mock_list_items"]; ok {
		t.Error("a grant approved without Connect lists the account's tools once Connect is on")
	}
}

func TestAccountChangesAfterConsentReachTheGrantsStreamAndTools(t *testing.T) {
	e := newEnv(t)
	e.enableConnect(t)
	access, _, _ := e.connectGrant(t, e.register(t, "Agent"), "boxes connect", nil)
	e.console(t, http.MethodPut, "connect/mock/policy", map[string]any{"tool": "list_items", "policy": "off"}, nil)
	if _, ok := e.rootTools(t, access)["mock_list_items"]; ok {
		t.Error("a tool that is off is listed")
	}
	if isError, text := e.rootTool(t, access, "", "mock_list_items", map[string]any{}); !isError || !strings.Contains(text, "is off") {
		t.Errorf("call of a tool that is off = %t %q", isError, text)
	}

	stream := e.rootStream(t, access)
	e.connectAccount(t, e.alice, "late")
	if event := readEvent(t, stream); !strings.Contains(event, "notifications/tools/list_changed") {
		t.Errorf("stream after a new connect = %q", event)
	}
	if _, ok := e.rootTools(t, access)["late_list_items"]; !ok {
		t.Error("an account connected after the consent is not listed")
	}
	if isError, text := e.rootTool(t, access, "", "late_create_item", map[string]any{"title": "x"}); isError || text != "create_item done" {
		t.Errorf("call of an account connected after the consent = %t %q", isError, text)
	}

	e.console(t, http.MethodDelete, "connect/mock", map[string]any{}, nil)
	if event := readEvent(t, stream); !strings.Contains(event, "notifications/tools/list_changed") {
		t.Errorf("stream after a disconnect = %q", event)
	}
	if _, ok := e.rootTools(t, access)["mock_create_item"]; ok {
		t.Error("a disconnected account's tool is listed")
	}
	e.connectAccount(t, e.alice, "mock")
	if event := readEvent(t, stream); !strings.Contains(event, "notifications/tools/list_changed") {
		t.Errorf("stream after a reconnect = %q", event)
	}
	if _, ok := e.rootTools(t, access)["mock_create_item"]; !ok {
		t.Error("an account connected again is not listed")
	}

	grants := e.grants(t)
	e.console(t, http.MethodDelete, "agents/"+grants[0].ID, map[string]any{}, nil)
	if _, err := io.ReadAll(stream); err != nil {
		t.Errorf("stream after the revoke: %v", err)
	}
	if resp := e.rpc(t, controlmcp.RootPath, access, "", "tools/list", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("tools/list after the revoke = %d", resp.StatusCode)
	}
}

func TestTheAllAccountsMigrationDropsTickedAccountsFencesOldCodesAndRunsAgain(t *testing.T) {
	e := newEnv(t)
	caps := oauth.Caps{MaxBoxes: 1, MaxRunning: 1, Days: 1}
	e.authorize(t, e.register(t, "Ticked"), caps)
	e.authorize(t, e.register(t, "Plain"), caps)
	ids := map[string]string{}
	for _, g := range e.grants(t) {
		ids[g.ClientName] = g.ID
	}
	conn, err := pgx.Connect(t.Context(), e.dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(t.Context()) }()
	rollback := `ALTER TABLE oauth_grants DROP COLUMN all_accounts; ALTER TABLE oauth_codes DROP COLUMN all_accounts;
		ALTER TABLE oauth_codes ADD COLUMN connectors text[]; DELETE FROM oauth_schema_migrations WHERE version = 5`
	if _, err := conn.Exec(t.Context(), rollback); err != nil {
		t.Fatalf("roll back before migration 5: %v", err)
	}
	if _, err := conn.Exec(t.Context(), "INSERT INTO oauth_connectors (grant_id, connect_grant) VALUES ($1, 'cg-mock')", ids["Ticked"]); err != nil {
		t.Fatalf("tick an account: %v", err)
	}
	for _, run := range []string{"on a database without it", "again after its record is deleted"} {
		pool, err := migrate.Open(t.Context(), e.dsn, oauth.Migrations)
		if err != nil {
			t.Fatalf("migration 5 %s: %v", run, err)
		}
		pool.Close()
		var kept bool
		q := "SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'oauth_codes' AND column_name = 'connectors')"
		if err := conn.QueryRow(t.Context(), q).Scan(&kept); err != nil || kept {
			t.Errorf("oauth_codes.connectors after migration 5 %s = %t, %v; want it gone, so an api before it can no longer issue or redeem a code", run, kept, err)
		}
		for name, id := range ids {
			var all bool
			var ticks int
			err := conn.QueryRow(t.Context(), `SELECT g.all_accounts, (SELECT count(*) FROM oauth_connectors n WHERE n.grant_id = g.id)
				FROM oauth_grants g WHERE g.id = $1`, id).Scan(&all, &ticks)
			if err != nil || all || ticks != 0 {
				t.Errorf("grant %s after migration 5 %s = all accounts %t, %d ticks, %v; want neither, so the user approves accounts again", name, run, all, ticks, err)
			}
		}
		if _, err := conn.Exec(t.Context(), "DELETE FROM oauth_schema_migrations WHERE version = 5"); err != nil {
			t.Fatalf("forget migration 5: %v", err)
		}
	}
}

func TestTheConsentForAChatGPTOnlyRegistrationClaimsNoVerifiedIdentity(t *testing.T) {
	e := newEnv(t)
	const chatGPT = "https://chatgpt.com/connector_platform_oauth_redirect"
	resp := e.post(t, oauth.RegisterPath, "application/json", fmt.Sprintf(`{"client_name":"cocoonbox support","redirect_uris":[%q],"token_endpoint_auth_method":"none"}`, chatGPT))
	var reg struct {
		ClientID string `json:"client_id"`
	}
	if resp.StatusCode != http.StatusCreated || json.UnmarshalRead(resp.Body, &reg) != nil || reg.ClientID == "" {
		t.Fatalf("register: %d", resp.StatusCode)
	}
	q := authorizeQuery(reg.ClientID, rand.Text()+rand.Text(), "boxes")
	q.Set("redirect_uri", chatGPT)
	q.Set("resource", e.resource)
	var consent oauth.Consent
	e.console(t, http.MethodPost, "oauth/check", map[string]any{"query": q.Encode()}, &consent)
	if consent.ClientName != "cocoonbox support" || consent.ClientHost != "" || consent.AnswersOnlyTo != "chatgpt.com" || consent.RedirectHost != "chatgpt.com" {
		t.Fatalf("consent = %+v", consent)
	}
}

type env struct {
	dsn       string
	waking    *wakeGate
	seen      *agentLog
	srv       *httptest.Server
	mux       *http.ServeMux
	control   *controlmcp.Server
	web       *console.Server
	boxes     *fakeBoxes
	client    *http.Client
	users     *users.Service
	authn     *auth.Authenticator
	resource  string
	alice     string
	userToken string
	broker    *connect.Service
	vendor    *connecttest.Vendor
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dsn := clustertest.EmptyDSN(t)
	us, err := users.Open(t.Context(), users.Options{
		DSN: dsn, MasterKeyFile: userstest.MasterKeyFile(t), GW: userstest.NewGW(), Tenants: userstest.NewTenants(),
		FirstBoxID: func(user string) string { return "cb-" + hex.EncodeToString([]byte(user))[:12] }, EnsureLimit: 4, PasswordCost: bcrypt.MinCost,
	})
	if err != nil {
		t.Fatalf("open users: %v", err)
	}
	t.Cleanup(us.Close)
	alice, err := us.Create(t.Context(), users.NewUser{Name: "alice", Password: alicePassword})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	userToken, err := us.RegenerateToken(t.Context(), alice.ID)
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	resource := srv.URL + strings.TrimSuffix(edge.MCPPrefix, "/")
	grants, err := oauth.Open(t.Context(), oauth.Options{DSN: dsn, Issuer: srv.URL, Resource: resource, Accounts: us})
	if err != nil {
		t.Fatalf("open oauth: %v", err)
	}
	t.Cleanup(grants.Close)
	authn := auth.New(us, us)
	store := &fakeBoxes{users: us, states: map[string]controlv1.BoxState{}}
	control := controlmcp.New(store, authn)
	control.EnableGrants(grants)
	web := console.New(us, store, 0, 2)
	web.EnableAgents(grants)
	signIns := account.New(us)
	signIns.EnableGrants(grants)
	web.EnableAccount(signIns)
	seen := &agentLog{}
	agent := newFakeAgent(t, seen)
	waking := &wakeGate{entered: make(chan struct{}, 1)}
	boxMCP := edge.NewMCP(fakeResolver{users: us, addr: agent.Listener.Addr().String(), waking: waking}, authn, fakeCredentials{})
	boxMCP.EnableGrants(grants)
	control.EnableBoxTools(boxMCP, us)
	mux.Handle(edge.MCPPrefix, boxMCP)
	mux.Handle(controlmcp.Path, control)
	mux.Handle(controlmcp.RootPath, control)
	mux.Handle(console.Prefix, web)
	mux.HandleFunc("GET "+grants.ResourceMetadataPath(), grants.ServeResourceMetadata)
	mux.HandleFunc("GET "+grants.ResourceMetadataPath()+"/", grants.ServeResourceMetadata)
	mux.HandleFunc("GET "+oauth.ServerMetadataPath, grants.ServeServerMetadata)
	mux.HandleFunc("POST "+oauth.TokenPath, grants.ServeToken)
	mux.HandleFunc("POST "+oauth.RegisterPath, grants.ServeRegister)
	mux.HandleFunc("POST "+oauth.RevokePath, grants.ServeRevoke)

	client := srv.Client()
	client.Jar, _ = cookiejar.New(nil)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	e := &env{
		dsn: dsn, waking: waking, seen: seen, srv: srv, mux: mux, control: control, web: web, boxes: store, client: client, users: us, authn: authn,
		resource: resource, alice: alice.ID, userToken: userToken,
	}
	e.console(t, http.MethodPost, "login", map[string]any{"name": "alice", "password": alicePassword}, nil)
	return e
}

func (e *env) register(t *testing.T, name string) string {
	t.Helper()
	resp := e.post(t, oauth.RegisterPath, "application/json", fmt.Sprintf(`{"client_name":%q,"redirect_uris":[%q],"token_endpoint_auth_method":"none"}`, name, callback))
	var reg struct {
		ClientID string `json:"client_id"`
	}
	if resp.StatusCode != http.StatusCreated || json.UnmarshalRead(resp.Body, &reg) != nil || reg.ClientID == "" {
		t.Fatalf("register: %d", resp.StatusCode)
	}
	return reg.ClientID
}

func (e *env) code(t *testing.T, clientID string, caps oauth.Caps, boxes ...string) (string, string, string) {
	t.Helper()
	verifier := rand.Text() + rand.Text()
	redirect := "http://127.0.0.1:43123/callback"
	q := authorizeQuery(clientID, verifier, "boxes")
	q.Set("redirect_uri", redirect)
	q.Set("resource", e.resource)
	var consent oauth.Consent
	e.console(t, http.MethodPost, "oauth/check", map[string]any{"query": q.Encode()}, &consent)
	if consent.ClientID != clientID || !consent.Loopback || consent.RedirectHost != "127.0.0.1:43123" {
		t.Fatalf("consent = %+v", consent)
	}
	var approved struct {
		Redirect string `json:"redirect"`
	}
	e.console(t, http.MethodPost, "oauth/approve", map[string]any{"query": q.Encode(), "max_boxes": caps.MaxBoxes, "max_running": caps.MaxRunning, "days": caps.Days, "boxes": boxes}, &approved)
	u, err := url.Parse(approved.Redirect)
	if err != nil || u.Query().Get("state") != "st" || u.Query().Get("iss") != e.srv.URL || u.Query().Get("code") == "" {
		t.Fatalf("redirect = %q", approved.Redirect)
	}
	return u.Query().Get("code"), verifier, redirect
}

func (e *env) authorize(t *testing.T, clientID string, caps oauth.Caps, boxes ...string) (string, string) {
	t.Helper()
	code, verifier, redirect := e.code(t, clientID, caps, boxes...)
	access, refresh, _ := e.token(t, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}, "redirect_uri": {redirect},
		"code_verifier": {verifier}, "resource": {e.resource},
	})
	return access, refresh
}

func (e *env) token(t *testing.T, form url.Values) (string, string, string) {
	t.Helper()
	resp := e.post(t, oauth.TokenPath, "application/x-www-form-urlencoded", form.Encode())
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		Scope        string `json:"scope"`
	}
	if resp.StatusCode != http.StatusOK || json.UnmarshalRead(resp.Body, &tok) != nil || tok.TokenType != "Bearer" || !strings.HasPrefix(tok.AccessToken, oauth.AccessPrefix) {
		t.Fatalf("token: %d", resp.StatusCode)
	}
	return tok.AccessToken, tok.RefreshToken, tok.Scope
}

func (e *env) tokenError(t *testing.T, form url.Values) (int, string) {
	t.Helper()
	resp := e.post(t, oauth.TokenPath, "application/x-www-form-urlencoded", form.Encode())
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func (e *env) rpc(t *testing.T, path, token, session, method string, params any) *http.Response {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, e.srv.URL+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", path, method, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func (e *env) result(t *testing.T, path, token, session, tool string, args map[string]any) (bool, string, jsontext.Value) {
	t.Helper()
	resp := e.rpc(t, path, token, session, "tools/call", map[string]any{"name": tool, "arguments": args})
	var out struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			Structured jsontext.Value `json:"structuredContent"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if resp.StatusCode != http.StatusOK || json.UnmarshalRead(resp.Body, &out) != nil || out.Error != nil || len(out.Result.Content) == 0 {
		t.Fatalf("%s: %d %+v", tool, resp.StatusCode, out.Error)
	}
	return out.Result.IsError, out.Result.Content[0].Text, out.Result.Structured
}

func (e *env) call(t *testing.T, token, tool string, args map[string]any) jsontext.Value {
	t.Helper()
	isError, text, structured := e.result(t, controlmcp.Path, token, "", tool, args)
	if isError {
		t.Fatalf("%s: %s", tool, text)
	}
	return structured
}

func (e *env) toolError(t *testing.T, token, tool string, args map[string]any) string {
	t.Helper()
	isError, text, _ := e.result(t, controlmcp.Path, token, "", tool, args)
	if !isError {
		t.Fatalf("%s succeeded: %s", tool, text)
	}
	return text
}

func (e *env) boxNames(t *testing.T, token string) []string {
	t.Helper()
	var list struct {
		Boxes []struct {
			Name string `json:"name"`
		} `json:"boxes"`
	}
	if err := json.Unmarshal(e.call(t, token, "box_list", map[string]any{}), &list); err != nil {
		t.Fatalf("box_list: %v", err)
	}
	var names []string
	for _, b := range list.Boxes {
		names = append(names, b.Name)
	}
	return names
}

func (e *env) grants(t *testing.T) []oauth.Grant {
	t.Helper()
	var agents struct {
		Grants []oauth.Grant `json:"grants"`
	}
	e.console(t, http.MethodGet, "agents", nil, &agents)
	return agents.Grants
}

func (e *env) console(t *testing.T, method, path string, body, out any) {
	t.Helper()
	st, data := e.consoleStatus(t, method, path, body)
	if st >= http.StatusMultipleChoices {
		t.Fatalf("%s %s: %d %s", method, path, st, data)
	}
	if out != nil {
		if err := json.Unmarshal([]byte(data), out); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
}

func (e *env) consoleStatus(t *testing.T, method, path string, body any) (int, string) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = bytes.NewReader(data)
	}
	req, _ := http.NewRequestWithContext(t.Context(), method, e.srv.URL+console.Prefix+"api/"+path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func (e *env) getJSON(t *testing.T, path string, out any) {
	t.Helper()
	resp, err := e.client.Get(e.srv.URL + path)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %v %v", path, err, resp)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.UnmarshalRead(resp.Body, out); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
}

func (e *env) post(t *testing.T, path, contentType, body string) *http.Response {
	t.Helper()
	resp, err := e.client.Post(e.srv.URL+path, contentType, strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func (e *env) approveAccount(t *testing.T, q url.Values) string {
	t.Helper()
	var approved struct {
		Redirect string `json:"redirect"`
	}
	e.console(t, http.MethodPost, "oauth/approve", map[string]any{"query": q.Encode()}, &approved)
	u, err := url.Parse(approved.Redirect)
	if err != nil || !strings.HasPrefix(approved.Redirect, q.Get("redirect_uri")+"?") || u.Query().Get("state") != "st" || u.Query().Get("iss") != e.srv.URL || u.Query().Get("code") == "" {
		t.Fatalf("redirect = %q", approved.Redirect)
	}
	return u.Query().Get("code")
}

func (e *env) redeemAccount(t *testing.T, q url.Values, verifier string) string {
	t.Helper()
	code := e.approveAccount(t, q)
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {q.Get("client_id")}, "redirect_uri": {q.Get("redirect_uri")}, "code_verifier": {verifier}}
	resp := e.post(t, oauth.TokenPath, "application/x-www-form-urlencoded", form.Encode())
	var tok map[string]any
	if resp.StatusCode != http.StatusOK || json.UnmarshalRead(resp.Body, &tok) != nil {
		t.Fatalf("token: %d", resp.StatusCode)
	}
	token, _ := tok["access_token"].(string)
	if !strings.HasPrefix(token, users.TokenPrefix) || tok["token_type"] != "Bearer" || tok["scope"] != oauth.AccountScope || tok["refresh_token"] != nil || tok["expires_in"] != nil {
		t.Fatalf("token answer = %v, want a device token with no expiry or refresh token", tok)
	}
	return token
}

func (e *env) enableConnect(t *testing.T) *connecttest.Vendor {
	t.Helper()
	vendor := connecttest.New()
	t.Cleanup(vendor.Close)
	broker, err := connect.Open(t.Context(), connect.Options{DSN: e.dsn, Keys: e.users, Sessions: e.users, PublicURL: e.srv.URL, AllowPrivate: true})
	if err != nil {
		t.Fatalf("open connect: %v", err)
	}
	t.Cleanup(broker.Close)
	e.broker, e.vendor = broker, vendor
	e.web.EnableConnect(broker)
	e.control.EnableConnectors(broker)
	e.mux.Handle(connect.MCPPath, broker.NewDoor(e.authn, connect.DoorMCP))
	bob, err := e.users.Create(t.Context(), users.NewUser{Name: "bob", Password: "bob-password"})
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}
	for _, name := range []string{"mock", "other", "stale"} {
		e.connectAccount(t, e.alice, name)
	}
	e.connectAccount(t, bob.ID, "theirs")
	conn, err := pgx.Connect(t.Context(), e.dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(t.Context()) }()
	if _, err := conn.Exec(t.Context(), "UPDATE connect_grants SET status = 'needs_reconnect' WHERE connector = 'stale'"); err != nil {
		t.Fatalf("lose stale: %v", err)
	}
	return vendor
}

func (e *env) connectAccount(t *testing.T, user, name string) {
	t.Helper()
	req := connect.StartRequest{User: user, Connector: "custom", Name: name, URL: e.vendor.KeyedURL(), Header: "X-Api-Key", Key: connecttest.Key}
	if _, err := e.broker.Start(t.Context(), req); err != nil {
		t.Fatalf("connect %s for %s: %v", name, user, err)
	}
}

func (e *env) connectConsent(t *testing.T, q url.Values) connectConsent {
	t.Helper()
	var consent connectConsent
	e.console(t, http.MethodPost, "oauth/check", map[string]any{"query": q.Encode()}, &consent)
	return consent
}

func (e *env) connectGrant(t *testing.T, clientID, scope string, boxes []string) (string, string, string) {
	t.Helper()
	verifier := rand.Text() + rand.Text()
	q := authorizeQuery(clientID, verifier, scope)
	var approved struct {
		Redirect string `json:"redirect"`
	}
	e.console(t, http.MethodPost, "oauth/approve", map[string]any{"query": q.Encode(), "max_boxes": 1, "max_running": 1, "days": 1, "boxes": boxes}, &approved)
	u, err := url.Parse(approved.Redirect)
	if err != nil {
		t.Fatalf("redirect = %q", approved.Redirect)
	}
	return e.token(t, url.Values{"grant_type": {"authorization_code"}, "code": {u.Query().Get("code")}, "client_id": {clientID}, "redirect_uri": {callback}, "code_verifier": {verifier}})
}

func (e *env) rootTools(t *testing.T, token string) map[string]string {
	t.Helper()
	var out struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				Annotations jsontext.Value `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	if resp := e.rpc(t, controlmcp.RootPath, token, "", "tools/list", nil); resp.StatusCode != http.StatusOK || json.UnmarshalRead(resp.Body, &out) != nil {
		t.Fatalf("unified tools/list: %d", resp.StatusCode)
	}
	tools := map[string]string{}
	for _, tool := range out.Result.Tools {
		tools[tool.Name] = string(tool.Annotations)
	}
	return tools
}

func (e *env) rootTool(t *testing.T, token, session, tool string, args map[string]any) (bool, string) {
	t.Helper()
	isError, text, _ := e.result(t, controlmcp.RootPath, token, session, tool, args)
	return isError, text
}

func (e *env) rootStream(t *testing.T, token string) io.ReadCloser {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, e.srv.URL+controlmcp.RootPath, nil)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := e.client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("unified stream: %v %v", err, resp)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp.Body
}

func (e *env) door(t *testing.T, token string) (int, string) {
	t.Helper()
	resp := e.rpc(t, connect.MCPPath, token, "", "tools/list", nil)
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func (e *env) boxOps() int {
	e.boxes.mu.Lock()
	defer e.boxes.mu.Unlock()
	return e.boxes.ops
}

type connectConsent struct {
	oauth.Consent
	Connectors []struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Account string `json:"account"`
	} `json:"connectors"`
}

type fakeBoxes struct {
	controlv1.UnimplementedBoxesServer
	users *users.Service

	mu     sync.Mutex
	states map[string]controlv1.BoxState
	ops    int
}

func (f *fakeBoxes) List(ctx context.Context, _ *controlv1.ListBoxesRequest) (*controlv1.ListBoxesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := &controlv1.ListBoxesResponse{}
	for _, b := range f.users.Boxes(auth.User(ctx)) {
		resp.Boxes = append(resp.Boxes, &controlv1.Box{Id: b.ID, Name: b.Name, State: f.states[b.ID]})
	}
	return resp, nil
}

func (f *fakeBoxes) Create(ctx context.Context, req *controlv1.CreateBoxRequest) (*controlv1.EnsureResponse, error) {
	if err := boxes.CheckStart(ctx); err != nil {
		return nil, err
	}
	record := boxes.AgentRecord(ctx)
	b, err := f.users.AddBox(ctx, users.Box{ID: "cb-" + hex.EncodeToString([]byte(rand.Text()))[:12], Owner: auth.User(ctx), Name: req.GetName(), Agent: record != nil})
	if err != nil {
		return nil, err
	}
	if record != nil {
		if err := record(ctx, b.ID); err != nil {
			return nil, err
		}
	}
	return f.start(b.ID, b.Name), nil
}

func (f *fakeBoxes) Ensure(ctx context.Context, req *controlv1.EnsureRequest) (*controlv1.EnsureResponse, error) {
	if err := boxes.CheckStart(ctx); err != nil {
		return nil, err
	}
	list := f.users.Boxes(auth.User(ctx))
	i := slices.IndexFunc(list, func(b users.Box) bool { return req.GetBoxId() == "" || b.ID == req.GetBoxId() })
	if i < 0 {
		return nil, fmt.Errorf("no box %s", req.GetBoxId())
	}
	return f.start(list[i].ID, list[i].Name), nil
}

func (f *fakeBoxes) Delete(ctx context.Context, ref *controlv1.BoxRef) (*controlv1.Operation, error) {
	if err := f.users.RemoveBox(ctx, auth.User(ctx), ref.GetBoxId()); err != nil {
		return nil, err
	}
	return &controlv1.Operation{Id: "op-delete", BoxId: ref.GetBoxId()}, nil
}

func (f *fakeBoxes) WatchOperation(_ *controlv1.WatchOperationRequest, stream controlv1.Boxes_WatchOperationServer) error {
	return stream.Send(&controlv1.OperationEvent{Phase: controlv1.Phase_PHASE_DONE, Detail: "done"})
}

func (f *fakeBoxes) Release(context.Context, string) error { return nil }

func (f *fakeBoxes) HibernateAll(context.Context, string) error { return nil }

func (f *fakeBoxes) DeleteState(context.Context, string) error { return nil }

func (f *fakeBoxes) start(id, name string) *controlv1.EnsureResponse {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[id] = controlv1.BoxState_BOX_STATE_RUNNING
	f.ops++
	return &controlv1.EnsureResponse{
		Box:       &controlv1.Box{Id: id, Name: name, State: controlv1.BoxState_BOX_STATE_RUNNING},
		Operation: &controlv1.Operation{Id: fmt.Sprint("op-", f.ops), BoxId: id},
	}
}

type fakeResolver struct {
	users  *users.Service
	addr   string
	waking *wakeGate
}

func (r fakeResolver) Resolve(ctx context.Context, user, box string) (machines.Endpoint, string, error) {
	if !r.users.HasBox(user, box) {
		return machines.Endpoint{}, "", status.Error(codes.NotFound, "no such box for this user (it may have been deleted)")
	}
	if r.waking.slow.Load() {
		r.waking.entered <- struct{}{}
		select {
		case <-ctx.Done():
			return machines.Endpoint{}, "", status.FromContextError(ctx.Err()).Err()
		case <-time.After(5 * time.Second):
		}
	}
	return machines.TCPEndpoint(r.addr), "w1", nil
}

func (fakeResolver) Reached(string) func() { return func() {} }

type agentLog struct {
	mu      sync.Mutex
	entries []string
}

func (l *agentLog) add(entry string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, entry)
}

func (l *agentLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.entries)
}

type wakeGate struct {
	slow    atomic.Bool
	entered chan struct{}
}

type fakeCredentials struct{}

func (fakeCredentials) Credential(box, _ string) string { return "cred:" + box }

func (fakeCredentials) ShareCredential(box, _, principal string) string {
	return "share:" + box + ":" + principal
}

func newFakeAgent(t *testing.T, seen *agentLog) *httptest.Server {
	t.Helper()
	agent := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		initialize := strings.Contains(string(body), `"initialize"`)
		switch {
		case r.Method == http.MethodDelete:
			seen.add("DELETE " + r.Header.Get("Mcp-Session-Id"))
		case initialize:
			seen.add("initialize")
		}
		w.Header().Set("X-Seen-Credential", r.Header.Get("X-Cocoonbox-Credential"))
		w.Header().Set("X-Seen-Authorization", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		if initialize {
			w.Header().Set("Mcp-Session-Id", "agent-session")
		}
		text, _ := json.Marshal(r.Header.Get("X-Cocoonbox-Credential") + " " + string(body))
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":` + string(text) + `}]}}`))
	}))
	agent.Config.Protocols = new(http.Protocols)
	agent.Config.Protocols.SetUnencryptedHTTP2(true)
	agent.Start()
	t.Cleanup(agent.Close)
	return agent
}

func authorizeQuery(clientID, verifier, scope string) url.Values {
	return url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {callback}, "code_challenge": {utils.Challenge(verifier)},
		"code_challenge_method": {"S256"}, "state": {"st"}, "scope": {scope},
	}
}

func readEvent(t *testing.T, stream io.Reader) string {
	t.Helper()
	buf := make([]byte, 512)
	n, err := stream.Read(buf)
	if err != nil {
		t.Fatalf("read the stream: %v", err)
	}
	return string(buf[:n])
}

func lifetime(us *users.Service, id, credential string) context.Context {
	ctx, _ := us.Lifetime(id, credential)
	return ctx
}
