// Package pglock implements distributed scheduler locks using PostgreSQL advisory locks.
// Mutual exclusion holds only while the backend session that acquired the lock survives.
// If a job's side effects must remain exclusive after session loss, the resource performing
// those side effects must fence stale workers.
package pglock

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/legrch/netgex/scheduler"
)

const (
	cleanupTimeout = 5 * time.Second
	tryLockSQL     = "SELECT pg_try_advisory_lock($1)"
	unlockSQL      = "SELECT pg_advisory_unlock($1)"
)

// Locker pins a PostgreSQL session for each acquired lock. The configured pool must connect
// directly to PostgreSQL or through a session-affine proxy. Transaction and statement pooling,
// including PgBouncer in those modes, is not supported.
type Locker struct {
	acquire func(context.Context) (connection, error)
	mu      sync.RWMutex
	lockIDs map[string]int64
}

var _ scheduler.Locker = (*Locker)(nil)

// New creates a Locker. A dedicated pool keeps long jobs from occupying the API pool. The pool
// must connect directly to PostgreSQL or through a session-affine proxy; transaction and
// statement pooling, including PgBouncer in those modes, is not supported. Advisory lock
// mutual exclusion holds while the backend session that acquired the lock survives. If a job's
// side effects must remain exclusive across session loss, the resource performing those side
// effects must fence stale workers.
func New(pool *pgxpool.Pool) *Locker {
	return &Locker{
		acquire: func(ctx context.Context) (connection, error) {
			conn, err := pool.Acquire(ctx)
			if err != nil {
				return nil, err
			}
			return poolConnection{conn}, nil
		},
		lockIDs: make(map[string]int64),
	}
}

// RegisterLock binds a job name to an advisory lock ID.
func (l *Locker) RegisterLock(jobName string, lockID int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for name, id := range l.lockIDs {
		switch {
		case id == lockID && name != jobName:
			return fmt.Errorf("lock ID %d already registered for job %q", lockID, name)
		case name == jobName && id != lockID:
			return fmt.Errorf("job %q already registered with lock ID %d", jobName, id)
		}
	}
	l.lockIDs[jobName] = lockID
	return nil
}

// Lock tries to acquire the job's lock on one pooled session. Unlock releases that session.
func (l *Locker) Lock(ctx context.Context, key string) (gocron.Lock, error) {
	l.mu.RLock()
	lockID, ok := l.lockIDs[key]
	l.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("no lock ID registered for job %q", key)
	}

	conn, err := l.acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire connection for advisory lock: %w", err)
	}
	acquired, err := queryLock(ctx, conn, tryLockSQL, lockID)
	if err != nil {
		// Lock stays within the caller's context. Close drops the socket even when it has ended.
		closeCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
		defer cancel()
		return nil, errors.Join(fmt.Errorf("try advisory lock (id=%d): %w", lockID, err), discard(closeCtx, conn))
	}
	if !acquired {
		conn.Release()
		return nil, fmt.Errorf("job %q (id=%d): %w", key, lockID, scheduler.ErrLocked)
	}
	return &lock{conn: conn, lockID: lockID}, nil
}

type lock struct {
	conn   connection
	lockID int64
}

func (l *lock) Unlock(ctx context.Context) error {
	// One deadline for the query and the discard after it.
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	released, err := queryLock(unlockCtx, l.conn, unlockSQL, l.lockID)
	if err == nil && !released {
		err = errors.New("session did not hold the advisory lock")
	}
	if err != nil {
		return errors.Join(fmt.Errorf("advisory unlock (id=%d): %w", l.lockID, err), discard(unlockCtx, l.conn))
	}
	l.conn.Release()
	return nil
}

func queryLock(ctx context.Context, conn connection, query string, lockID int64) (bool, error) {
	var result bool
	if err := conn.QueryRow(ctx, query, lockID).Scan(&result); err != nil {
		return false, err
	}
	// Treat cancellation racing with the response as uncertain.
	return result, ctx.Err()
}

type connection interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Release()
	Discard(ctx context.Context) error
}

type poolConnection struct {
	*pgxpool.Conn
}

func (c poolConnection) Discard(ctx context.Context) error {
	// Remove the session from the pool before closing it.
	conn := c.Hijack()
	socket := conn.PgConn().Conn()
	if secure, ok := socket.(*tls.Conn); ok {
		socket = secure.NetConn() // Closing TLS may wait for a write of its own.
	}
	stop := context.AfterFunc(ctx, func() { _ = socket.Close() })
	defer stop()
	err := conn.Close(ctx)
	// After a query that timed out pgx has marked the connection closed and closes it in the
	// background, up to 15 seconds later. PostgreSQL ends the session, and frees the lock, once
	// it sees the socket closed. The cancel request of pgx has a connection of its own.
	_ = socket.Close()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func discard(ctx context.Context, conn connection) error {
	if err := conn.Discard(ctx); err != nil {
		return fmt.Errorf("discard advisory lock connection: %w", err)
	}
	return nil
}
