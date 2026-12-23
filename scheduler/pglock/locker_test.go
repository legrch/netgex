package pglock

import (
	"context"
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/scheduler"
)

const testLockID = int64(100)

func TestRegisterLock(t *testing.T) {
	l := New(nil)
	require.NoError(t, l.RegisterLock("job-a", testLockID))
	require.NoError(t, l.RegisterLock("job-a", testLockID))
	require.ErrorContains(t, l.RegisterLock("job-b", testLockID), "already registered for job")
	require.ErrorContains(t, l.RegisterLock("job-a", testLockID+1), "already registered with lock ID")
}

func TestLockUnregisteredKey(t *testing.T) {
	l := New(nil)
	_, err := l.Lock(context.Background(), "unknown-job")
	require.ErrorContains(t, err, "no lock ID registered")
}

func TestUncertainAcquireDiscardsConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn := &fakeConn{
		query: func(queryCtx context.Context, sql string, id int64) pgx.Row {
			assert.Same(t, ctx, queryCtx)
			assert.Equal(t, tryLockSQL, sql)
			assert.Equal(t, testLockID, id)
			// The reply and cancellation can race after the server has acquired the lock.
			cancel()
			return fakeRow{result: true}
		},
	}
	l := newFakeLocker(t, conn)
	lock, err := l.Lock(ctx, "job-a")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, lock)
	assertDiscarded(t, conn)
	// The discard is bounded by the caller's context, which has ended.
	assert.ErrorIs(t, conn.closeErr, context.Canceled)
}

func TestUncertainUnlockDiscardsConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn := &fakeConn{
		query: func(queryCtx context.Context, sql string, id int64) pgx.Row {
			assert.Equal(t, testLockID, id)
			require.NoError(t, queryCtx.Err())
			if sql == tryLockSQL {
				return fakeRow{result: true}
			}
			assert.Equal(t, unlockSQL, sql)
			_, bounded := queryCtx.Deadline()
			assert.True(t, bounded)
			return fakeRow{err: context.DeadlineExceeded}
		},
	}
	l := newFakeLocker(t, conn)
	lock, err := l.Lock(ctx, "job-a")
	require.NoError(t, err)
	assert.Zero(t, conn.released)
	cancel()
	require.ErrorIs(t, lock.Unlock(ctx), context.DeadlineExceeded)
	assertDiscarded(t, conn)
	assert.NoError(t, conn.closeErr)
}

func TestFailedUnlockTakesOneCleanupTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := &fakeConn{blockDiscard: true}
		conn.query = func(ctx context.Context, sql string, _ int64) pgx.Row {
			if sql == tryLockSQL {
				return fakeRow{result: true}
			}
			<-ctx.Done()
			return fakeRow{err: ctx.Err()}
		}
		lock, err := newFakeLocker(t, conn).Lock(context.Background(), "job-a")
		require.NoError(t, err)

		start := time.Now()
		require.ErrorIs(t, lock.Unlock(context.Background()), context.DeadlineExceeded)
		assert.Equal(t, cleanupTimeout, time.Since(start))
		assertDiscarded(t, conn)
	})
}

func TestFailedLockDiscardIsBounded(t *testing.T) {
	queryErr := errors.New("query failed")
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		want    time.Duration
	}{
		{"by the caller's deadline", time.Second, time.Second},
		{"by the cleanup timeout", time.Hour, cleanupTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn := &fakeConn{blockDiscard: true}
				conn.query = func(context.Context, string, int64) pgx.Row { return fakeRow{err: queryErr} }
				l := newFakeLocker(t, conn)
				ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
				defer cancel()

				start := time.Now()
				_, err := l.Lock(ctx, "job-a")
				require.ErrorIs(t, err, queryErr)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				assert.Equal(t, tc.want, time.Since(start))
				assertDiscarded(t, conn)
			})
		})
	}
}

func assertDiscarded(t *testing.T, c *fakeConn) {
	t.Helper()
	assert.Equal(t, 1, c.discarded)
	assert.Zero(t, c.released)
	assert.True(t, c.closeBounded)
}

func newFakeLocker(t *testing.T, conn connection) *Locker {
	t.Helper()
	l := New(nil)
	l.acquire = func(context.Context) (connection, error) { return conn, nil }
	require.NoError(t, l.RegisterLock("job-a", testLockID))
	return l
}

type fakeConn struct {
	query        func(context.Context, string, int64) pgx.Row
	released     int
	discarded    int
	closeBounded bool
	closeErr     error
	blockDiscard bool // Discard waits until its context ends.
}

func (c *fakeConn) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	id, ok := args[0].(int64)
	if !ok {
		return fakeRow{err: errors.New("expected int64 lock ID")}
	}
	return c.query(ctx, sql, id)
}

func (c *fakeConn) Release() { c.released++ }

func (c *fakeConn) Discard(ctx context.Context) error {
	c.discarded++
	_, c.closeBounded = ctx.Deadline()
	c.closeErr = ctx.Err()
	if c.blockDiscard {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

type fakeRow struct {
	result bool
	err    error
}

func (r fakeRow) Scan(dest ...any) error {
	*dest[0].(*bool) = r.result
	return r.err
}

func TestPostgresLock(t *testing.T) {
	url := postgresURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	poolA := connect(t, ctx, url)
	poolB := connect(t, ctx, url)
	a, b := New(poolA), New(poolB)
	lockID := time.Now().UnixNano()
	require.NoError(t, a.RegisterLock("job", lockID))
	require.NoError(t, b.RegisterLock("job", lockID))

	acquireCtx, cancelAcquire := context.WithCancel(ctx)
	defer cancelAcquire()
	first, err := a.Lock(acquireCtx, "job")
	require.NoError(t, err)
	t.Cleanup(func() {
		if first != nil {
			assert.NoError(t, first.Unlock(context.Background()))
		}
	})
	require.EqualValues(t, 1, poolA.Stat().AcquiredConns())
	contender, err := b.Lock(ctx, "job")
	if contender != nil {
		t.Cleanup(func() { assert.NoError(t, contender.Unlock(context.Background())) })
	}
	require.ErrorIs(t, err, scheduler.ErrLocked)
	require.Zero(t, poolB.Stat().AcquiredConns())

	cancelAcquire()
	err = first.Unlock(acquireCtx)
	first = nil
	require.NoError(t, err)
	require.Zero(t, poolA.Stat().AcquiredConns())
	second, err := b.Lock(ctx, "job")
	require.NoError(t, err)
	require.NoError(t, second.Unlock(ctx))
}

func postgresURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("NETGEX_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set NETGEX_TEST_DATABASE_URL to run the PostgreSQL advisory lock test")
	}
	return url
}

func connect(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(ctx, url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, pool.Ping(ctx))
	return pool
}
