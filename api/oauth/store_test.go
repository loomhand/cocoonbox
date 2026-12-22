package oauth

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/loomhand/cocoonbox/api/cluster/clustertest"
	"github.com/loomhand/cocoonbox/api/users"
	"github.com/loomhand/cocoonbox/api/users/userstest"
	"github.com/loomhand/cocoonbox/api/utils"
)

const (
	agentClient   = "agent"
	ageSpentToken = "UPDATE oauth_tokens SET spent_at = spent_at - interval '1 minute' WHERE spent"
)

func TestEndingAGrantEndsItsCallsInAnotherApiWhenNoNotifyCanFollowTheWrite(t *testing.T) {
	tests := []struct {
		name string
		end  func(t *testing.T, s *Service, user string, g grantTokens)
	}{
		{
			name: "revoke",
			end: func(t *testing.T, s *Service, user string, g grantTokens) {
				if err := s.Revoke(t.Context(), user, g.id); err != nil {
					t.Fatalf("Revoke: %v", err)
				}
			},
		},
		{
			name: "revoke all",
			end: func(t *testing.T, s *Service, user string, _ grantTokens) {
				if err := s.RevokeAll(t.Context(), user); err != nil {
					t.Fatalf("RevokeAll: %v", err)
				}
			},
		},
		{
			name: "revoke by token",
			end: func(t *testing.T, s *Service, _ string, g grantTokens) {
				if code := postForm(t, s.ServeRevoke, url.Values{"token": {g.access}, "client_id": {agentClient}}).Code; code != http.StatusOK {
					t.Fatalf("revoke endpoint answered %d", code)
				}
			},
		},
		{
			name: "refresh replay",
			end: func(t *testing.T, s *Service, _ string, g grantTokens) {
				if code, _ := refreshForm(t, s, g.refresh); code != http.StatusOK {
					t.Fatalf("the first refresh answered %d", code)
				}
				if _, err := s.store.pool.Exec(t.Context(), ageSpentToken); err != nil {
					t.Fatalf("age the spent token: %v", err)
				}
				if code, _ := refreshForm(t, s, g.refresh); code != http.StatusBadRequest {
					t.Fatalf("the replayed refresh answered %d", code)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dsn := clustertest.EmptyDSN(t)
			writer := openUsers(t, dsn)
			alice, err := writer.Create(t.Context(), users.NewUser{Name: "alice"})
			if err != nil {
				t.Fatalf("create alice: %v", err)
			}
			listener := openUsers(t, dsn)
			go listener.Listen(t.Context())
			bob, err := writer.Create(t.Context(), users.NewUser{Name: "bob"})
			if err != nil {
				t.Fatalf("create bob: %v", err)
			}
			clustertest.WaitFor(t, "the other api listens", func() bool { _, err := listener.Get(bob.ID); return err == nil })
			s, err := Open(t.Context(), Options{DSN: dsn, Issuer: "https://cb.example", Resource: "https://cb.example/mcp", Accounts: lostEnd{writer}})
			if err != nil {
				t.Fatalf("open oauth: %v", err)
			}
			t.Cleanup(s.Close)
			cfg, err := pgxpool.ParseConfig(dsn)
			if err != nil {
				t.Fatalf("parse dsn: %v", err)
			}
			cfg.ConnConfig.Tracer = userstest.LateNotifyFails{}
			pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
			if err != nil {
				t.Fatalf("open traced pool: %v", err)
			}
			s.store.pool.Close()
			s.store.pool = pool
			g := issueGrant(t, s, alice.ID)
			calls, done := listener.Lifetime(alice.ID, g.id)
			t.Cleanup(done)
			if calls.Err() != nil {
				t.Fatal("the grant's calls ended before the revoke")
			}
			tt.end(t, s, alice.ID, g)
			clustertest.WaitFor(t, "the other api ends the grant's calls", func() bool { return calls.Err() != nil })
		})
	}
}

func TestARevokeByTokenThatRollsBackNamesNoGrant(t *testing.T) {
	dsn := clustertest.EmptyDSN(t)
	writer := openUsers(t, dsn)
	alice, err := writer.Create(t.Context(), users.NewUser{Name: "alice"})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	s, err := Open(t.Context(), Options{DSN: dsn, Issuer: "https://cb.example", Resource: "https://cb.example/mcp", Accounts: writer})
	if err != nil {
		t.Fatalf("open oauth: %v", err)
	}
	t.Cleanup(s.Close)
	g := issueGrant(t, s, alice.ID)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.ConnConfig.Tracer = notifyFails{}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open traced pool: %v", err)
	}
	s.store.pool.Close()
	s.store.pool = pool
	if id, err := s.store.revokeByToken(t.Context(), utils.HashHex(g.access), agentClient); id != "" || err == nil {
		t.Fatalf("revokeByToken = %q, %v; want no grant and the rollback's error", id, err)
	}
	if grants, err := s.store.grants(t.Context(), alice.ID); err != nil || len(grants) != 1 {
		t.Errorf("grants after the rolled-back revoke = %d, %v; want the grant kept", len(grants), err)
	}
}

func TestARefusedRefreshNamesWhyAndWhoseGrant(t *testing.T) {
	writer, s := openService(t)
	tests := []struct {
		user   string
		client string
		spoil  func(t *testing.T, g *grantTokens)
		want   string
	}{
		{"unknown", agentClient, func(_ *testing.T, g *grantTokens) { g.refresh = randomToken(refreshPrefix) }, refusedNotFound},
		{"mismatch", "another-client", func(*testing.T, *grantTokens) {}, refusedClientMismatch},
		{"expired", agentClient, func(t *testing.T, g *grantTokens) {
			if _, err := s.store.pool.Exec(t.Context(), "UPDATE oauth_grants SET expires_at = now() - interval '1 minute' WHERE id = $1", g.id); err != nil {
				t.Fatalf("expire the grant: %v", err)
			}
		}, refusedExpired},
		{"expired-retry", agentClient, func(t *testing.T, g *grantTokens) {
			if _, err := s.store.refresh(t.Context(), utils.HashHex(g.refresh), agentClient, newIssued()); err != nil {
				t.Fatalf("the first refresh: %v", err)
			}
			if _, err := s.store.pool.Exec(t.Context(), "UPDATE oauth_grants SET expires_at = now() - interval '1 minute' WHERE id = $1", g.id); err != nil {
				t.Fatalf("expire the grant: %v", err)
			}
		}, refusedExpired},
		{"replayed", agentClient, func(t *testing.T, g *grantTokens) {
			if _, err := s.store.refresh(t.Context(), utils.HashHex(g.refresh), agentClient, newIssued()); err != nil {
				t.Fatalf("the first refresh: %v", err)
			}
			if _, err := s.store.pool.Exec(t.Context(), ageSpentToken); err != nil {
				t.Fatalf("age the spent token: %v", err)
			}
		}, refusedReplayed},
	}
	for _, tt := range tests {
		t.Run(tt.user, func(t *testing.T) {
			user, err := writer.Create(t.Context(), users.NewUser{Name: tt.user})
			if err != nil {
				t.Fatalf("create %s: %v", tt.user, err)
			}
			g := issueGrant(t, s, user.ID)
			tt.spoil(t, &g)
			want := refusal{reason: tt.want, grant: g.id, user: user.ID}
			if tt.want == refusedNotFound {
				want = refusal{reason: tt.want}
			}
			_, err = s.store.refresh(t.Context(), utils.HashHex(g.refresh), tt.client, newIssued())
			if got, ok := errors.AsType[*refusal](err); !ok || *got != want || !errors.Is(err, errInvalidGrant) {
				t.Errorf("refresh = %v, want the invalid grant %v", err, &want)
			}
		})
	}
}

func TestTheRefreshTokenSpentLastGetsItsPairAgainOnlyWithinTheGrace(t *testing.T) {
	writer, s := openService(t)
	tests := []struct {
		name     string
		between  func(t *testing.T, next string)
		answered bool
		kept     bool
	}{
		{"retry", func(*testing.T, string) {}, true, true},
		{"past-grace", func(t *testing.T, _ string) {
			if _, err := s.store.pool.Exec(t.Context(), ageSpentToken); err != nil {
				t.Fatalf("age the spent token: %v", err)
			}
		}, false, false},
		{"no-spent-time", func(t *testing.T, _ string) {
			if _, err := s.store.pool.Exec(t.Context(), "UPDATE oauth_tokens SET spent_at = NULL WHERE spent"); err != nil {
				t.Fatalf("clear the spent time: %v", err)
			}
		}, false, false},
		{"older", func(t *testing.T, next string) {
			if code, _ := refreshForm(t, s, next); code != http.StatusOK {
				t.Fatalf("the second refresh answered %d", code)
			}
		}, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			user, err := writer.Create(t.Context(), users.NewUser{Name: tt.name})
			if err != nil {
				t.Fatalf("create user: %v", err)
			}
			g := issueGrant(t, s, user.ID)
			code, first := refreshForm(t, s, g.refresh)
			if code != http.StatusOK || first.Refresh == g.refresh || first.Access == g.access {
				t.Fatalf("the first refresh answered %d, %+v", code, first)
			}
			tt.between(t, first.Refresh)
			code, again := refreshForm(t, s, g.refresh)
			want := http.StatusBadRequest
			if tt.answered {
				want = http.StatusOK
			}
			if code != want || tt.answered && again != first {
				t.Errorf("the refresh sent again answered %d, same pair %t; want %d", code, again == first, want)
			}
			if grants, err := s.store.grants(t.Context(), user.ID); err != nil || (len(grants) == 1) != tt.kept {
				t.Errorf("grants after it = %d, %v; want the grant kept %t", len(grants), err, tt.kept)
			}
			if !tt.answered {
				return
			}
			if code, next := refreshForm(t, s, first.Refresh); code != http.StatusOK || next == first {
				t.Errorf("the pair answered twice did not rotate: %d", code)
			}
		})
	}
}

func TestARefreshReportsTheTimeLeftOnTheAccessToken(t *testing.T) {
	writer, s := openService(t)
	tests := []struct {
		name  string
		retry bool
		age   string
		left  time.Duration
	}{
		{"grant-ends-first", false, "UPDATE oauth_grants SET expires_at = now() + interval '3 minutes' WHERE id = $1", 3 * time.Minute},
		{"retry", true, "UPDATE oauth_tokens SET expires_at = now() + interval '50 minutes' WHERE grant_id = $1 AND NOT refresh", 50 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			user, err := writer.Create(t.Context(), users.NewUser{Name: tt.name})
			if err != nil {
				t.Fatalf("create user: %v", err)
			}
			g := issueGrant(t, s, user.ID)
			if tt.retry {
				if code, _ := refreshForm(t, s, g.refresh); code != http.StatusOK {
					t.Fatalf("the first refresh answered %d", code)
				}
			}
			if _, err := s.store.pool.Exec(t.Context(), tt.age, g.id); err != nil {
				t.Fatalf("shorten the lifetime: %v", err)
			}
			rec := postForm(t, s.ServeToken, url.Values{"grant_type": {refreshToken}, refreshToken: {g.refresh}, "client_id": {agentClient}})
			var reply struct {
				ExpiresIn int `json:"expires_in"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
				t.Fatalf("decode the token answer: %v", err)
			}
			if got := time.Duration(reply.ExpiresIn) * time.Second; got > tt.left || got < tt.left-time.Minute {
				t.Errorf("the refresh answered %d, expires_in %v; want at most %v", rec.Code, got, tt.left)
			}
		})
	}
}

func TestConcurrentRefreshesOfOneTokenGetTheSamePair(t *testing.T) {
	writer, s := openService(t)
	user, err := writer.Create(t.Context(), users.NewUser{Name: "alice"})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	g := issueGrant(t, s, user.ID)
	hold, err := s.store.pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = hold.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := hold.Exec(t.Context(), "SELECT FROM oauth_grants WHERE id = $1 FOR UPDATE", g.id); err != nil {
		t.Fatalf("lock the grant: %v", err)
	}
	var (
		wg    sync.WaitGroup
		codes [2]int
		pairs [2]tokenPair
	)
	for i := range pairs {
		wg.Go(func() { codes[i], pairs[i] = refreshForm(t, s, g.refresh) })
	}
	clustertest.WaitFor(t, "both refreshes wait for the grant", func() bool {
		var waiting int
		err := s.store.pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&waiting)
		return err == nil && waiting == len(pairs)
	})
	if err := hold.Commit(t.Context()); err != nil {
		t.Fatalf("release the grant: %v", err)
	}
	wg.Wait()
	if codes != [2]int{http.StatusOK, http.StatusOK} || pairs[0] != pairs[1] {
		t.Errorf("concurrent refreshes answered %v, same pair %t", codes, pairs[0] == pairs[1])
	}
}

type tokenPair struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
}

type grantTokens struct {
	id, access, refresh string
}

type lostEnd struct {
	*users.Service
}

func (lostEnd) EndCredential(context.Context, string) {}

type notifyFails struct{}

func (notifyFails) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, "pg_notify") {
		return ctx
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	return canceled
}

func (notifyFails) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func openService(t *testing.T) (*users.Service, *Service) {
	t.Helper()
	dsn := clustertest.EmptyDSN(t)
	writer := openUsers(t, dsn)
	s, err := Open(t.Context(), Options{DSN: dsn, Issuer: "https://cb.example", Resource: "https://cb.example/mcp", Accounts: writer})
	if err != nil {
		t.Fatalf("open oauth: %v", err)
	}
	t.Cleanup(s.Close)
	return writer, s
}

func openUsers(t *testing.T, dsn string) *users.Service {
	t.Helper()
	us, err := users.Open(t.Context(), users.Options{
		DSN: dsn, MasterKeyFile: userstest.MasterKeyFile(t), GW: userstest.NewGW(), Tenants: userstest.NewTenants(),
		FirstBoxID: func(user string) string { return "cb-" + utils.HashHex(user)[:12] }, EnsureLimit: 4, PasswordCost: bcrypt.MinCost,
	})
	if err != nil {
		t.Fatalf("open users: %v", err)
	}
	t.Cleanup(us.Close)
	return us
}

func refreshForm(t *testing.T, s *Service, refresh string) (int, tokenPair) {
	t.Helper()
	form := url.Values{"grant_type": {refreshToken}, refreshToken: {refresh}, "client_id": {agentClient}}
	rec := postForm(t, s.ServeToken, form)
	var pair tokenPair
	if err := json.Unmarshal(rec.Body.Bytes(), &pair); err != nil {
		t.Errorf("decode the token answer: %v", err)
	}
	return rec.Code, pair
}

func issueGrant(t *testing.T, s *Service, user string) grantTokens {
	t.Helper()
	g := grantTokens{id: grantPrefix + utils.RandomHex(grantIDBytes), access: randomToken(AccessPrefix), refresh: randomToken(refreshPrefix)}
	c := code{
		user: user, client: client{id: agentClient}, caps: Caps{MaxBoxes: 1, MaxRunning: 1}, chosen: []string{},
		grantExpires: time.Now().Add(time.Hour), expiresAt: time.Now().Add(time.Minute), codeSHA256: utils.HashHex(randomToken("code_")),
	}
	if err := s.store.addCode(t.Context(), c); err != nil {
		t.Fatalf("addCode: %v", err)
	}
	if _, err := s.store.redeem(t.Context(), c.codeSHA256, g.id, &issued{access: utils.HashHex(g.access), refresh: utils.HashHex(g.refresh)}, func(code) error { return nil }); err != nil {
		t.Fatalf("redeem: %v", err)
	}
	return g
}

func newIssued() *issued {
	return &issued{access: utils.HashHex(randomToken(AccessPrefix)), refresh: utils.HashHex(randomToken(refreshPrefix))}
}

func postForm(t *testing.T, serve http.HandlerFunc, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	serve(rec, req)
	return rec
}
