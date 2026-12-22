package cluster

import (
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/projecteru2/core/log"
)

const (
	leaderLock  = 0x6362_6c65_6164 // "cblead"
	leaderRetry = 5 * time.Second
	leaderCheck = 2 * time.Second
	// leaderIdle ends the session of a leader whose checks stop reaching the server, which frees the lock.
	leaderIdle = 3 * leaderCheck
	// leaderGrace outlasts the failing check by which an old leader stops, before a new one starts.
	leaderGrace   = 2*leaderCheck + time.Second
	unlockTimeout = 5 * time.Second
)

// Work runs until its context ends.
type Work func(ctx context.Context)

// Advisory names one advisory lock and whether it is taken shared.
type Advisory struct {
	Name   string
	Shared bool
}

// Lead runs lead while this process holds the leader lock, until ctx ends; lead's context ends when the lock is lost, and Lead waits for lead to return before it competes again.
func (s *Store) Lead(ctx context.Context, lead Work) {
	logger := log.WithFunc("cluster.Store.Lead")
	for ctx.Err() == nil {
		held, err := s.leadOnce(ctx, lead)
		switch {
		case ctx.Err() != nil:
		case held:
			logger.Warnf(ctx, "lost the leader lock: %v", err)
		case err != nil:
			logger.Warnf(ctx, "leader lock: %v", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(leaderRetry):
		}
	}
}

// Lock holds the advisory lock of name in every process until the returned func runs.
func (s *Store) Lock(ctx context.Context, name string) (func(), error) {
	return lock(ctx, s.locks, Advisory{Name: name})
}

// LockLong is Lock on connections kept for holds that last a save.
func (s *Store) LockLong(ctx context.Context, name string) (func(), error) {
	return lock(ctx, s.longLocks, Advisory{Name: name})
}

// LockLongAll takes locks in order on one connection of LockLong's pool and holds them until the returned func runs.
func (s *Store) LockLongAll(ctx context.Context, locks ...Advisory) (func(), error) {
	return lock(ctx, s.longLocks, locks...)
}

// LockProvision is Lock on connections kept for a machine's provisioning.
func (s *Store) LockProvision(ctx context.Context, name string) (func(), error) {
	return lock(ctx, s.provisionLocks, Advisory{Name: name})
}

// leadOnce waits for the leader lock and runs lead until the lock is lost; it reports whether it held the lock.
func (s *Store) leadOnce(ctx context.Context, lead Work) (bool, error) {
	conn, err := pgx.ConnectConfig(ctx, s.leader.Copy())
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if _, err = conn.Exec(ctx, fmt.Sprintf("SET idle_session_timeout = %d", leaderIdle.Milliseconds())); err != nil {
		return false, err
	}
	if _, err = conn.Exec(ctx, "SELECT pg_advisory_lock($1)", int64(leaderLock)); err != nil {
		return false, err
	}
	log.WithFunc("cluster.Store.leadOnce").Info(ctx, "took the leader lock")
	check := func() error {
		checkCtx, cancel := context.WithTimeout(ctx, leaderCheck)
		defer cancel()
		_, checkErr := conn.Exec(checkCtx, "SELECT 1")
		return checkErr
	}
	select {
	case <-ctx.Done():
		return true, ctx.Err()
	case <-time.After(leaderGrace):
	}
	if err = check(); err != nil {
		return true, err
	}
	leading, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		lead(leading)
	}()
	tick := time.Tick(leaderCheck)
	for err == nil {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-tick:
			err = check()
		}
	}
	stop()
	<-done
	return true, err
}

func lock(ctx context.Context, pool *pgxpool.Pool, locks ...Advisory) (func(), error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	drop := func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unlockTimeout)
		defer cancel()
		_ = conn.Hijack().Close(closeCtx)
	}
	for _, a := range locks {
		if _, err := conn.Exec(ctx, advisorySQL("lock", a.Shared), lockKey(a.Name)); err != nil {
			// a canceled wait may still have taken the lock, which only closing the session drops.
			drop()
			return nil, fmt.Errorf("lock %s: %w", a.Name, err)
		}
	}
	return func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unlockTimeout)
		defer cancel()
		for _, a := range slices.Backward(locks) {
			if _, err := conn.Exec(unlockCtx, advisorySQL("unlock", a.Shared), lockKey(a.Name)); err != nil {
				drop()
				return
			}
		}
		conn.Release()
	}, nil
}

func advisorySQL(verb string, shared bool) string {
	if shared {
		return "SELECT pg_advisory_" + verb + "_shared($1)"
	}
	return "SELECT pg_advisory_" + verb + "($1)"
}

func lockKey(name string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("cocoonbox-lock:" + name))
	return int64(h.Sum64()) //nolint:gosec // a lock key, its sign does not matter
}
