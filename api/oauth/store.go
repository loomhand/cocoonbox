package oauth

import (
	"cmp"
	"context"
	"crypto/rand"
	"embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/loomhand/cocoonbox/api/migrate"
	"github.com/loomhand/cocoonbox/api/users"
)

const (
	migrationLock = 0x63626f61 // "cboa"

	grantColumns = `g.id, g.user_id, g.client_id, g.client_name, g.client_host, g.max_boxes, g.max_running, g.created_at, g.expires_at,
		g.used_at, g.seen, g.all_accounts, ARRAY(SELECT b.box_id FROM oauth_boxes b WHERE b.grant_id = g.id ORDER BY b.box_id),
		ARRAY(SELECT c.box_id FROM oauth_chosen c WHERE c.grant_id = g.id ORDER BY c.box_id)`

	refusedNotFound       = "not_found"
	refusedClientMismatch = "client_mismatch"
	refusedExpired        = "expired"
	refusedReplayed       = "replayed"
)

var (
	// Migrations is the oauth tables' schema.
	Migrations = migrate.Set{FS: migrations, Table: "oauth_schema_migrations", Lock: migrationLock}

	//go:embed migrations/*.sql
	migrations embed.FS
)

// code is an authorization code's consent, kept until the client redeems it once; label names a first-party client's device.
type code struct {
	user         string
	client       client
	redirectURI  string
	challenge    string
	caps         Caps
	chosen       []string
	allAccounts  bool
	label        string
	grantExpires time.Time
	expiresAt    time.Time
	codeSHA256   string
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// issued holds the sha256 of a new access token and of its refresh token.
type issued struct {
	access  string
	refresh string
}

type refusal struct {
	reason string
	grant  string
	user   string
}

func (r *refusal) Error() string {
	if r.grant == "" {
		return "reason=" + r.reason
	}
	return fmt.Sprintf("reason=%s grant=%s user=%s", r.reason, r.grant, r.user)
}

func (r *refusal) Unwrap() error { return errInvalidGrant }

type store struct {
	pool *pgxpool.Pool
}

func openStore(ctx context.Context, dsn string) (*store, error) {
	pool, err := migrate.Open(ctx, dsn, Migrations)
	if err != nil {
		return nil, err
	}
	return &store{pool: pool}, nil
}

func (s *store) close() { s.pool.Close() }

// key returns the secret that signs registered client ids, made once for every replica.
func (s *store) key(ctx context.Context) ([]byte, error) {
	secret := make([]byte, secretBytes)
	_, _ = rand.Read(secret)
	if _, err := s.pool.Exec(ctx, "INSERT INTO oauth_key (id, secret) VALUES (1, $1) ON CONFLICT DO NOTHING", secret); err != nil {
		return nil, fmt.Errorf("make client key: %w", err)
	}
	if err := s.pool.QueryRow(ctx, "SELECT secret FROM oauth_key WHERE id = 1").Scan(&secret); err != nil {
		return nil, fmt.Errorf("read client key: %w", err)
	}
	return secret, nil
}

func (s *store) addCode(ctx context.Context, c code) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM oauth_codes WHERE expires_at < now()"); err != nil {
			return fmt.Errorf("prune codes: %w", err)
		}
		_, err := tx.Exec(ctx, `INSERT INTO oauth_codes (code_sha256, user_id, client_id, client_name, client_host, redirect_uri,
			code_challenge, max_boxes, max_running, grant_expires_at, expires_at, account, label, chosen, all_accounts)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
			c.codeSHA256, c.user, c.client.id, c.client.name, c.client.host, c.redirectURI, c.challenge, c.caps.MaxBoxes, c.caps.MaxRunning,
			c.grantExpires, c.expiresAt, c.client.firstParty, c.label, c.chosen, c.allAccounts)
		if err != nil {
			return fmt.Errorf("add code: %w", err)
		}
		return nil
	})
}

// redeem spends the code even when check refuses it and issues tokens on the client's live grant of the user, renewed, or a new one; a first-party code gets no grant.
func (s *store) redeem(ctx context.Context, codeSHA256, grantID string, tokens issued, check func(code) error) (code, error) {
	stored := code{codeSHA256: codeSHA256}
	var refused error
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `DELETE FROM oauth_codes WHERE code_sha256 = $1 RETURNING user_id, client_id, client_name, client_host,
			redirect_uri, code_challenge, max_boxes, max_running, grant_expires_at, expires_at, account, label, chosen, all_accounts`, codeSHA256).Scan(
			&stored.user, &stored.client.id, &stored.client.name, &stored.client.host, &stored.redirectURI, &stored.challenge,
			&stored.caps.MaxBoxes, &stored.caps.MaxRunning, &stored.grantExpires, &stored.expiresAt, &stored.client.firstParty, &stored.label,
			&stored.chosen, &stored.allAccounts)
		if errors.Is(err, pgx.ErrNoRows) {
			return errInvalidGrant
		}
		if err != nil {
			return fmt.Errorf("take code: %w", err)
		}
		if refused = check(stored); refused != nil || stored.client.firstParty {
			return nil
		}
		if _, err = tx.Exec(ctx, "SELECT id FROM users WHERE id = $1 FOR UPDATE", stored.user); err != nil {
			return fmt.Errorf("lock user: %w", err)
		}
		existing, err := liveGrant(ctx, tx, stored.user, stored.client.id)
		if err != nil {
			return err
		}
		if existing != "" {
			grantID = existing
			_, err = tx.Exec(ctx, `UPDATE oauth_grants SET client_name = $2, client_host = $3, max_boxes = $4, max_running = $5, expires_at = $6,
				all_accounts = $7 WHERE id = $1`, grantID, stored.client.name, stored.client.host, stored.caps.MaxBoxes, stored.caps.MaxRunning,
				stored.grantExpires, stored.allAccounts)
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO oauth_grants (id, user_id, client_id, client_name, client_host, max_boxes, max_running, expires_at, all_accounts)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, grantID, stored.user, stored.client.id, stored.client.name, stored.client.host,
				stored.caps.MaxBoxes, stored.caps.MaxRunning, stored.grantExpires, stored.allAccounts)
		}
		if err != nil {
			return fmt.Errorf("add grant: %w", err)
		}
		if err = choose(ctx, tx, stored.user, grantID, stored.chosen); err != nil {
			return err
		}
		return insertTokens(ctx, tx, grantID, tokens, stored.grantExpires)
	})
	return stored, cmp.Or(err, refused)
}

// refresh spends the refresh token, issues tokens in its place and reports whether its grant reaches accounts; a refused one is a *refusal, and the one spent last, sent again, revokes its grant unless tokens are its unused successors within replayGrace.
func (s *store) refresh(ctx context.Context, refreshSHA256, clientID string, tokens issued) (bool, error) {
	var (
		replayed *refusal
		accounts bool
	)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var (
			grantID, client, user string
			spent                 bool
			expiresAt             time.Time
		)
		err := tx.QueryRow(ctx, `SELECT g.id, g.client_id, g.user_id, t.spent, g.expires_at, g.all_accounts
			FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id WHERE t.sha256 = $1 AND t.refresh FOR UPDATE OF g, t`, refreshSHA256).Scan(
			&grantID, &client, &user, &spent, &expiresAt, &accounts)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return &refusal{reason: refusedNotFound}
		case err != nil:
			return fmt.Errorf("read refresh token: %w", err)
		case client != clientID:
			return &refusal{reason: refusedClientMismatch, grant: grantID, user: user}
		case spent:
			var retried bool
			if err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM oauth_tokens t JOIN oauth_tokens n ON n.grant_id = t.grant_id
				WHERE t.sha256 = $1 AND t.spent_at > now() - make_interval(secs => $3) AND n.sha256 = $2 AND NOT n.spent AND n.expires_at > now())`,
				refreshSHA256, tokens.refresh, replayGrace.Seconds()).Scan(&retried); err != nil {
				return fmt.Errorf("read the successor of a spent refresh token: %w", err)
			}
			if retried {
				return nil
			}
			replayed = &refusal{reason: refusedReplayed, grant: grantID, user: user}
			if _, err = tx.Exec(ctx, "DELETE FROM oauth_grants WHERE id = $1", grantID); err != nil {
				return err
			}
			return endedIn(ctx, tx, []string{grantID})
		case !time.Now().Before(expiresAt):
			return &refusal{reason: refusedExpired, grant: grantID, user: user}
		}
		if _, err := tx.Exec(ctx, "DELETE FROM oauth_tokens WHERE grant_id = $1 AND (spent OR (NOT refresh AND expires_at < now()))", grantID); err != nil {
			return fmt.Errorf("prune tokens: %w", err)
		}
		if _, err := tx.Exec(ctx, "UPDATE oauth_tokens SET spent = true, spent_at = now() WHERE sha256 = $1", refreshSHA256); err != nil {
			return fmt.Errorf("spend refresh token: %w", err)
		}
		return insertTokens(ctx, tx, grantID, tokens, expiresAt)
	})
	switch {
	case err != nil:
		return false, err
	case replayed != nil:
		return false, replayed
	}
	return accounts, nil
}

func (s *store) liveGrant(ctx context.Context, user, client string) (string, error) {
	return liveGrant(ctx, s.pool, user, client)
}

func (s *store) byAccess(ctx context.Context, sum string) (Grant, error) {
	rows, err := s.pool.Query(ctx, "SELECT "+grantColumns+` FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id
		WHERE t.sha256 = $1 AND NOT t.refresh AND t.expires_at > now() AND g.expires_at > now()`, sum)
	if err != nil {
		return Grant{}, fmt.Errorf("read access token: %w", err)
	}
	g, err := pgx.CollectExactlyOneRow(rows, scanGrant)
	if errors.Is(err, pgx.ErrNoRows) {
		return Grant{}, ErrInvalidToken
	}
	return g, err
}

func (s *store) liveGrants(ctx context.Context, ids []string) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, "SELECT id FROM oauth_grants WHERE id = ANY($1)", ids)
	if err != nil {
		return nil, fmt.Errorf("read live grants: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read live grants: %w", err)
	}
	live := make(map[string]bool, len(found))
	for _, id := range found {
		live[id] = true
	}
	return live, nil
}

func (s *store) touch(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, "UPDATE oauth_grants SET used_at = now() WHERE id = $1", id)
	return err
}

func (s *store) grants(ctx context.Context, user string) ([]Grant, error) {
	rows, err := s.pool.Query(ctx, "SELECT "+grantColumns+" FROM oauth_grants g WHERE g.user_id = $1 ORDER BY g.created_at DESC", user)
	if err != nil {
		return nil, fmt.Errorf("list grants: %w", err)
	}
	return pgx.CollectRows(rows, scanGrant)
}

func (s *store) revoke(ctx context.Context, user, id string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "DELETE FROM oauth_grants WHERE id = $1 AND user_id = $2", id, user)
		switch {
		case err != nil:
			return fmt.Errorf("revoke grant: %w", err)
		case tag.RowsAffected() == 0:
			return ErrNotFound
		}
		return endedIn(ctx, tx, []string{id})
	})
}

func (s *store) revokeAll(ctx context.Context, user string) ([]string, error) {
	var ids []string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "DELETE FROM oauth_grants WHERE user_id = $1 RETURNING id", user)
		if err != nil {
			return err
		}
		if ids, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
		return endedIn(ctx, tx, ids)
	})
	if err != nil {
		return nil, fmt.Errorf("revoke grants: %w", err)
	}
	return ids, nil
}

func (s *store) revokeByToken(ctx context.Context, sum, clientID string) (string, error) {
	var id string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `DELETE FROM oauth_grants g USING oauth_tokens t WHERE t.grant_id = g.id AND t.sha256 = $1 AND g.client_id = $2
			RETURNING g.id`, sum, clientID).Scan(&id); err != nil {
			return err
		}
		return endedIn(ctx, tx, []string{id})
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", nil
	case err != nil:
		return "", err
	}
	return id, nil
}

func (s *store) markSeen(ctx context.Context, user string) error {
	_, err := s.pool.Exec(ctx, "UPDATE oauth_grants SET seen = true WHERE user_id = $1 AND NOT seen", user)
	return err
}

func (s *store) setChosen(ctx context.Context, user, id string, boxes []string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "SELECT id FROM oauth_grants WHERE id = $1 AND user_id = $2 FOR UPDATE", id, user)
		switch {
		case err != nil:
			return fmt.Errorf("lock grant: %w", err)
		case tag.RowsAffected() == 0:
			return ErrNotFound
		}
		return choose(ctx, tx, user, id, boxes)
	})
}

func (s *store) chosen(ctx context.Context, id string) ([]string, error) {
	rows, err := s.pool.Query(ctx, "SELECT box_id FROM oauth_chosen WHERE grant_id = $1 ORDER BY box_id", id)
	if err != nil {
		return nil, fmt.Errorf("list chosen boxes: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (s *store) grantBoxes(ctx context.Context, id string) ([]string, error) {
	rows, err := s.pool.Query(ctx, "SELECT box_id FROM oauth_boxes WHERE grant_id = $1 ORDER BY box_id", id)
	if err != nil {
		return nil, fmt.Errorf("list grant boxes: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (s *store) addBox(ctx context.Context, grant, box string) error {
	_, err := s.pool.Exec(ctx, "INSERT INTO oauth_boxes (box_id, grant_id) VALUES ($1, $2)", box, grant)
	return err
}

func liveGrant(ctx context.Context, q querier, user, client string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT id FROM oauth_grants WHERE user_id = $1 AND client_id = $2 AND expires_at > now()
		ORDER BY created_at DESC LIMIT 1`, user, client).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read live grant: %w", err)
	}
	return id, nil
}

// choose makes boxes the chosen set of grant id, keeping only user's own boxes, never an agent's.
func choose(ctx context.Context, tx pgx.Tx, user, id string, boxes []string) error {
	if _, err := tx.Exec(ctx, "DELETE FROM oauth_chosen WHERE grant_id = $1", id); err != nil {
		return fmt.Errorf("clear chosen boxes: %w", err)
	}
	_, err := tx.Exec(ctx, `INSERT INTO oauth_chosen (grant_id, box_id) SELECT $1, b.id FROM boxes b
		WHERE b.id = ANY($2) AND b.owner = $3 AND NOT b.agent`, id, boxes, user)
	if err != nil {
		return fmt.Errorf("choose boxes: %w", err)
	}
	return nil
}

func endedIn(ctx context.Context, tx pgx.Tx, ids []string) error {
	if _, err := tx.Exec(ctx, "SELECT pg_notify($1, id) FROM unnest($2::text[]) AS id", users.EndedChannel, ids); err != nil {
		return fmt.Errorf("notify %s: %w", users.EndedChannel, err)
	}
	return nil
}

func insertTokens(ctx context.Context, tx pgx.Tx, grantID string, tokens issued, grantExpires time.Time) error {
	accessExpires := time.Now().Add(accessTTL)
	if grantExpires.Before(accessExpires) {
		accessExpires = grantExpires
	}
	_, err := tx.Exec(ctx, "INSERT INTO oauth_tokens (sha256, grant_id, refresh, expires_at) VALUES ($1, $2, false, $3), ($4, $2, true, $5)",
		tokens.access, grantID, accessExpires, tokens.refresh, grantExpires)
	if err != nil {
		return fmt.Errorf("add tokens: %w", err)
	}
	return nil
}

func scanGrant(row pgx.CollectableRow) (Grant, error) {
	var g Grant
	err := row.Scan(&g.ID, &g.User, &g.ClientID, &g.ClientName, &g.ClientHost, &g.MaxBoxes, &g.MaxRunning, &g.CreatedAt, &g.ExpiresAt,
		&g.UsedAt, &g.Seen, &g.AllAccounts, &g.Boxes, &g.Chosen)
	return g, err
}
