package spindle

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is a thread-safe test Clock simulating ClockBound's [Earliest, Latest] bounds.
type fakeClock struct {
	mu       sync.Mutex
	base     time.Time
	offset   time.Duration
	earliest time.Duration // offset from true time (<= 0)
	latest   time.Duration // offset from true time (>= 0)
	status   ClockStatus
	err      error
}

func newFakeClock(halfWidth time.Duration) *fakeClock {
	return &fakeClock{
		earliest: -halfWidth,
		latest:   halfWidth,
		status:   ClockStatusSynchronized,
	}
}

func (f *fakeClock) Now() (ClockReading, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return ClockReading{}, f.err
	}
	var t time.Time
	if f.base.IsZero() {
		t = time.Now().Add(f.offset)
	} else {
		t = f.base.Add(f.offset)
	}
	return ClockReading{
		Earliest: t.Add(f.earliest),
		Latest:   t.Add(f.latest),
		Status:   f.status,
	}, nil
}

func (f *fakeClock) Close() {}

func (f *fakeClock) setStatus(s ClockStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = s
}

func (f *fakeClock) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeClock) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.offset += d
}

// memLockStore is an in-memory PostgreSQL-semantics lock table for deterministic unit tests.
type memRow struct {
	owner      string
	token      int64
	leaseUntil int64
}

type memLockStore struct {
	mu          sync.Mutex
	rows        map[string]*memRow
	upsertDelay time.Duration
	onUpsert    func()
}

func newMemLockStore() *memLockStore {
	return &memLockStore{rows: make(map[string]*memRow)}
}

var (
	memDriverOnce sync.Once
	memStoresMu   sync.Mutex
	memStores     = map[string]*memLockStore{}
	memStoreSeq   atomic.Int64
)

func openMemDB(t *testing.T, store *memLockStore) *sql.DB {
	t.Helper()
	memDriverOnce.Do(func() {
		sql.Register("spindle_mem_pg", &memDriver{})
	})
	dsn := fmt.Sprintf("mem_%d", memStoreSeq.Add(1))
	memStoresMu.Lock()
	memStores[dsn] = store
	memStoresMu.Unlock()
	t.Cleanup(func() {
		memStoresMu.Lock()
		delete(memStores, dsn)
		memStoresMu.Unlock()
	})
	db, err := sql.Open("spindle_mem_pg", dsn)
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

type memDriver struct{}

func (d *memDriver) Open(name string) (driver.Conn, error) {
	memStoresMu.Lock()
	s, ok := memStores[name]
	memStoresMu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown mem store %q", name)
	}
	return &memConn{store: s}, nil
}

type memConn struct {
	store *memLockStore
}

func (c *memConn) Prepare(query string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *memConn) Close() error                              { return nil }
func (c *memConn) Begin() (driver.Tx, error)                 { return nil, errors.New("unused") }

func (c *memConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	q := strings.TrimSpace(query)
	switch {
	case strings.HasPrefix(q, "CREATE TABLE"):
		return driver.RowsAffected(0), nil
	case strings.HasPrefix(q, "UPDATE") && strings.Contains(q, "lease_until = 0"):
		name := args[0].Value.(string)
		owner := args[1].Value.(string)
		tok := args[2].Value.(int64)
		c.store.mu.Lock()
		defer c.store.mu.Unlock()
		r, ok := c.store.rows[name]
		if !ok || r.owner != owner || r.token != tok {
			return driver.RowsAffected(0), nil
		}
		r.leaseUntil = 0
		r.token++
		return driver.RowsAffected(1), nil
	default:
		return nil, fmt.Errorf("unexpected ExecContext query: %s", q)
	}
}

func (c *memConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q := strings.TrimSpace(query)
	switch {
	case strings.HasPrefix(q, "SELECT owner, token, lease_until"):
		name := args[0].Value.(string)
		c.store.mu.Lock()
		defer c.store.mu.Unlock()
		r, ok := c.store.rows[name]
		if !ok {
			return &memRows{cols: []string{"owner", "token", "lease_until"}}, nil
		}
		return &memRows{
			cols: []string{"owner", "token", "lease_until"},
			data: [][]driver.Value{{r.owner, r.token, r.leaseUntil}},
		}, nil

	case strings.HasPrefix(q, "INSERT INTO"):
		name := args[0].Value.(string)
		owner := args[1].Value.(string)
		newLease := args[2].Value.(int64)
		earliest := args[3].Value.(int64)

		c.store.mu.Lock()
		delay := c.store.upsertDelay
		cb := c.store.onUpsert
		c.store.mu.Unlock()

		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if cb != nil {
			cb()
		}

		c.store.mu.Lock()
		defer c.store.mu.Unlock()
		r, ok := c.store.rows[name]
		if !ok {
			c.store.rows[name] = &memRow{owner: owner, token: 1, leaseUntil: newLease}
			return &memRows{cols: []string{"token"}, data: [][]driver.Value{{int64(1)}}}, nil
		}
		if r.owner == owner || r.leaseUntil <= earliest {
			r.owner = owner
			r.token++
			r.leaseUntil = newLease
			return &memRows{cols: []string{"token"}, data: [][]driver.Value{{r.token}}}, nil
		}
		return &memRows{cols: []string{"token"}}, nil

	case strings.HasPrefix(q, "UPDATE") && strings.Contains(q, "RETURNING token"):
		newLease := args[0].Value.(int64)
		name := args[1].Value.(string)
		owner := args[2].Value.(string)
		oldTok := args[3].Value.(int64)
		earliest := args[4].Value.(int64)

		c.store.mu.Lock()
		defer c.store.mu.Unlock()
		r, ok := c.store.rows[name]
		if !ok || r.owner != owner || r.token != oldTok || r.leaseUntil <= earliest {
			return &memRows{cols: []string{"token"}}, nil
		}
		r.token++
		r.leaseUntil = newLease
		return &memRows{cols: []string{"token"}, data: [][]driver.Value{{r.token}}}, nil

	default:
		return nil, fmt.Errorf("unexpected QueryContext query: %s", q)
	}
}

type memRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *memRows) Columns() []string { return r.cols }
func (r *memRows) Close() error      { return nil }
func (r *memRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestNewDefaults(t *testing.T) {
	lock, err := New(nil, "mytable", "mylock")
	if err != nil {
		t.Fatal(err)
	}
	if lock.duration != 10 {
		t.Errorf("default duration = %d; want 10", lock.duration)
	}
	if lock.table != "mytable" {
		t.Errorf("table = %s; want mytable", lock.table)
	}
	if lock.name != "mylock" {
		t.Errorf("name = %s; want mylock", lock.name)
	}
	if lock.id == "" || lock.Id() == "" {
		t.Error("id should be auto-generated")
	}
	if lock.Id() != lock.id {
		t.Errorf("Id() = %s; want %s", lock.Id(), lock.id)
	}
	if lock.logger == nil {
		t.Error("logger should be set by default")
	}
}

func TestNewWithOptions(t *testing.T) {
	logger := log.New(io.Discard, "", 0)
	clk := newFakeClock(time.Millisecond)
	lock, err := New(nil, "mytable", "mylock",
		WithId("custom-id"),
		WithDuration(5),
		WithEnsureTable(true),
		WithClock(clk),
		WithLogger(logger),
		WithDebug(true),
	)
	if err != nil {
		t.Fatal(err)
	}
	if lock.id != "custom-id" {
		t.Errorf("id = %s; want custom-id", lock.id)
	}
	if lock.duration != 5 {
		t.Errorf("duration = %d; want 5", lock.duration)
	}
	if !lock.ensureTable {
		t.Error("ensureTable should be true")
	}
	if lock.clock != clk {
		t.Error("clock should match provided clock")
	}
	if lock.logger != logger {
		t.Error("logger should match provided logger")
	}
	if !lock.debug {
		t.Error("debug should be true")
	}
}

func TestNewInvalidTableName(t *testing.T) {
	for _, name := range []string{"", "1abc", "my table", "foo;bar", "DROP TABLE x"} {
		_, err := New(nil, name, "n")
		if err != ErrInvalidTableName {
			t.Errorf("New(nil, %q, ...) err = %v; want ErrInvalidTableName", name, err)
		}
	}
}

func TestNewMinDuration(t *testing.T) {
	lock, err := New(nil, "t", "n", WithDuration(2))
	if err != nil {
		t.Fatal(err)
	}
	if lock.duration != 5 {
		t.Errorf("duration = %d; want 5 (minimum)", lock.duration)
	}
}

func TestRunNilDB(t *testing.T) {
	lock, err := New(nil, "t", "n", WithClock(newFakeClock(time.Millisecond)))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	lock.Run(context.Background(), done)
	if err := <-done; !errors.Is(err, ErrNilDB) {
		t.Fatalf("Run with nil db err = %v; want ErrNilDB", err)
	}
}

func TestTokenConcurrency(t *testing.T) {
	lock, err := New(nil, "t", "n")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := int64(1); i <= 100; i++ {
		v := i
		wg.Add(2)
		go func() {
			defer wg.Done()
			lock.setToken(v)
		}()
		go func() {
			defer wg.Done()
			_ = lock.token()
		}()
	}
	wg.Wait()
}

func TestSafeNowValidation(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name    string
		reading ClockReading
		err     error
		wantErr error
	}{
		{
			name:    "synchronized valid",
			reading: ClockReading{Earliest: now, Latest: now.Add(time.Millisecond), Status: ClockStatusSynchronized},
			wantErr: nil,
		},
		{
			name:    "unknown status fails closed",
			reading: ClockReading{Earliest: now, Latest: now.Add(time.Millisecond), Status: ClockStatusUnknown},
			wantErr: ErrClockUnsynchronized,
		},
		{
			name:    "free running fails closed",
			reading: ClockReading{Earliest: now, Latest: now.Add(time.Millisecond), Status: ClockStatusFreeRunning},
			wantErr: ErrClockUnsynchronized,
		},
		{
			name:    "disrupted fails closed",
			reading: ClockReading{Earliest: now, Latest: now.Add(time.Millisecond), Status: ClockStatusDisrupted},
			wantErr: ErrClockUnsynchronized,
		},
		{
			name:    "inverted bounds fails closed",
			reading: ClockReading{Earliest: now.Add(time.Second), Latest: now, Status: ClockStatusSynchronized},
			wantErr: ErrClockUnsynchronized,
		},
		{
			name:    "zero timestamp fails closed",
			reading: ClockReading{Earliest: time.Time{}, Latest: now, Status: ClockStatusSynchronized},
			wantErr: ErrClockUnsynchronized,
		},
		{
			name:    "underlying clock error propagates",
			err:     errors.New("shm error"),
			wantErr: errors.New("shm error"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := &staticClock{r: tc.reading, err: tc.err}
			_, err := safeNow(clk)
			if tc.wantErr == nil && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("expected error %v, got nil", tc.wantErr)
				}
				if errors.Is(tc.wantErr, ErrClockUnsynchronized) && !errors.Is(err, ErrClockUnsynchronized) {
					t.Fatalf("got error %v, want ErrClockUnsynchronized", err)
				}
			}
		})
	}
}

type staticClock struct {
	r   ClockReading
	err error
}

func (s *staticClock) Now() (ClockReading, error) { return s.r, s.err }
func (s *staticClock) Close()                     {}

func TestFailoverOnGracefulRelease(t *testing.T) {
	store := newMemLockStore()
	db := openMemDB(t, store)
	clkA := newFakeClock(2 * time.Millisecond)
	clkB := newFakeClock(2 * time.Millisecond)
	discard := log.New(io.Discard, "", 0)

	var mu sync.Mutex
	var tokenA, tokenB int64
	var ctxA context.Context
	aLeader := make(chan struct{})
	bLeader := make(chan struct{})
	var onceA, onceB sync.Once

	quitA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	doneA := make(chan error, 1)

	lockA, err := New(db, "locktable", "mylock",
		WithId("node-A"),
		WithDuration(5),
		WithEnsureTable(true),
		WithClock(clkA),
		WithLogger(discard),
		WithLeaderCallback(nil, func(lctx context.Context, state LeaderState) {
			if state.Leader {
				mu.Lock()
				tokenA = state.Token
				ctxA = lctx
				mu.Unlock()
				onceA.Do(func() { close(aLeader) })
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	lockA.Run(quitA, doneA)

	select {
	case <-aLeader:
	case <-time.After(3 * time.Second):
		t.Fatal("Node A did not become leader")
	}

	quitB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	doneB := make(chan error, 1)

	lockB, err := New(db, "locktable", "mylock",
		WithId("node-B"),
		WithDuration(5),
		WithClock(clkB),
		WithLogger(discard),
		WithLeaderCallback(nil, func(lctx context.Context, state LeaderState) {
			if state.Leader {
				mu.Lock()
				tokenB = state.Token
				mu.Unlock()
				onceB.Do(func() { close(bLeader) })
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	lockB.Run(quitB, doneB)

	// Confirm Node B does not steal leadership while Node A is active.
	select {
	case <-bLeader:
		t.Fatal("Node B stole leadership while Node A was active")
	case <-time.After(400 * time.Millisecond):
	}

	// Gracefully cancel Node A; its leader context must be cancelled and
	// release() must expire lease_until in place while advancing token.
	cancelA()
	<-doneA

	mu.Lock()
	aCtxDone := ctxA.Err() != nil
	tokA := tokenA
	mu.Unlock()
	if !aCtxDone {
		t.Fatal("Node A leader context was not cancelled on shutdown")
	}

	select {
	case <-bLeader:
	case <-time.After(8 * time.Second):
		t.Fatal("Node B did not take over after Node A released")
	}

	mu.Lock()
	tokB := tokenB
	mu.Unlock()
	if tokB <= tokA {
		t.Fatalf("expected strictly monotonic token: tokenB=%d <= tokenA=%d", tokB, tokA)
	}

	cancelB()
	<-doneB
}

func TestTokenSupersededDropsLeadership(t *testing.T) {
	store := newMemLockStore()
	db := openMemDB(t, store)
	clk := newFakeClock(time.Millisecond)
	discard := log.New(io.Discard, "", 0)

	aLeader := make(chan struct{})
	aLost := make(chan struct{})
	var onceLeader, onceLost sync.Once
	var leaderCtx atomic.Pointer[context.Context]

	quit, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)

	lock, err := New(db, "locktable", "superseded_lock",
		WithId("node-A"),
		WithDuration(5),
		WithClock(clk),
		WithLogger(discard),
		WithLeaderCallback(nil, func(lctx context.Context, state LeaderState) {
			if state.Leader {
				c := lctx
				leaderCtx.Store(&c)
				onceLeader.Do(func() { close(aLeader) })
			} else if leaderCtx.Load() != nil {
				onceLost.Do(func() { close(aLost) })
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	lock.Run(quit, done)

	select {
	case <-aLeader:
	case <-time.After(3 * time.Second):
		t.Fatal("Node A did not become leader")
	}

	// Simulate another process superseding the lock token in PostgreSQL.
	store.mu.Lock()
	store.rows["superseded_lock"].owner = "rogue-node"
	store.rows["superseded_lock"].token += 10
	store.rows["superseded_lock"].leaseUntil = time.Now().Add(time.Minute).UnixNano()
	store.mu.Unlock()

	select {
	case <-aLost:
	case <-time.After(6 * time.Second):
		t.Fatal("Node A did not drop leadership after token was superseded")
	}

	c := *leaderCtx.Load()
	if c.Err() == nil {
		t.Fatal("Node A leader context should be cancelled after supersession")
	}

	cancel()
	<-done
}

func TestClockUnsynchronizedFailClosed(t *testing.T) {
	store := newMemLockStore()
	db := openMemDB(t, store)
	clk := newFakeClock(time.Millisecond)
	discard := log.New(io.Discard, "", 0)

	becameLeader := make(chan struct{})
	lostLeader := make(chan struct{})
	var onceLeader, onceLost sync.Once
	var hadLeader atomic.Bool

	quit, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)

	lock, err := New(db, "locktable", "unsync_lock",
		WithId("node-A"),
		WithDuration(5),
		WithClock(clk),
		WithLogger(discard),
		WithLeaderCallback(nil, func(lctx context.Context, state LeaderState) {
			if state.Leader {
				hadLeader.Store(true)
				onceLeader.Do(func() { close(becameLeader) })
			} else if hadLeader.Load() {
				onceLost.Do(func() { close(lostLeader) })
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	lock.Run(quit, done)

	select {
	case <-becameLeader:
	case <-time.After(3 * time.Second):
		t.Fatal("Node A did not become leader")
	}

	// Simulate ClockBound losing sync; node must fail closed and drop leadership.
	clk.setStatus(ClockStatusUnknown)

	select {
	case <-lostLeader:
	case <-time.After(6 * time.Second):
		t.Fatal("Node A did not fail closed when ClockBound went UNKNOWN")
	}

	cancel()
	<-done
}

func TestStalledAcquireRefusesExpiredLease(t *testing.T) {
	store := newMemLockStore()
	db := openMemDB(t, store)
	clk := newFakeClock(time.Millisecond)
	// Advance clock by more than the 5s lease duration while the UPSERT is in flight.
	store.onUpsert = func() {
		clk.advance(6 * time.Second)
	}

	discard := log.New(io.Discard, "", 0)
	lock, err := New(db, "locktable", "stalled_lock",
		WithId("node-A"),
		WithDuration(5),
		WithClock(clk),
		WithLogger(discard),
	)
	if err != nil {
		t.Fatal(err)
	}

	ok, _, err := lock.attemptLeader(context.Background(), clk, 5*time.Second, 250*time.Millisecond)
	if ok {
		t.Fatal("expected attemptLeader to reject already-expired lease after stalled RPC")
	}
	if !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("expected ErrLeaseExpired, got %v", err)
	}
}

func TestClockSkewNoPrematureTakeover(t *testing.T) {
	store := newMemLockStore()
	db := openMemDB(t, store)
	discard := log.New(io.Discard, "", 0)

	// Fix a shared true physical time t0, with opposite bounded clock uncertainty:
	// Node A sees [t0 - 100ms, t0 + 100ms], Node B sees [t0 - 100ms, t0 + 100ms].
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clkA := &fakeClock{base: t0, earliest: -100 * time.Millisecond, latest: 100 * time.Millisecond, status: ClockStatusSynchronized}
	clkB := &fakeClock{base: t0, earliest: -100 * time.Millisecond, latest: 100 * time.Millisecond, status: ClockStatusSynchronized}

	lockA, err := New(db, "locktable", "skew_lock", WithId("node-A"), WithDuration(5), WithClock(clkA), WithLogger(discard))
	if err != nil {
		t.Fatal(err)
	}
	lockB, err := New(db, "locktable", "skew_lock", WithId("node-B"), WithDuration(5), WithClock(clkB), WithLogger(discard))
	if err != nil {
		t.Fatal(err)
	}

	// Node A acquires at t0; lease_until = t0 + 100ms + 5s = t0 + 5.1s.
	ok, _, err := lockA.attemptLeader(context.Background(), clkA, 5*time.Second, 250*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("Node A acquire failed: ok=%v err=%v", ok, err)
	}
	tokA := lockA.token()

	// Advance true time to t0 + 5.05s:
	// Node A's Latest is t0 + 5.15s (>= lease_until 5.1s), so Node A cannot renew.
	// Node B's Earliest is t0 + 4.95s (< lease_until 5.1s), so Node B STILL cannot take over yet.
	clkA.advance(5050 * time.Millisecond)
	clkB.advance(5050 * time.Millisecond)

	if err := lockA.heartbeat(context.Background(), clkA, 5*time.Second, 250*time.Millisecond); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("expected Node A heartbeat to fail with ErrLeaseExpired, got %v", err)
	}
	if ok, _, _ := lockB.attemptLeader(context.Background(), clkB, 5*time.Second, 250*time.Millisecond); ok {
		t.Fatal("Node B must NOT take over before Earliest >= lease_until")
	}

	// Advance true time to t0 + 5.25s:
	// Node B's Earliest is t0 + 5.15s (>= lease_until 5.1s), so takeover succeeds cleanly.
	clkB.advance(200 * time.Millisecond)
	ok, _, err = lockB.attemptLeader(context.Background(), clkB, 5*time.Second, 250*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("Node B takeover after full bound failed: ok=%v err=%v", ok, err)
	}
	if lockB.token() <= tokA {
		t.Fatalf("expected strictly monotonic token: B=%d <= A=%d", lockB.token(), tokA)
	}
}
