package spindle

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

var (
	// ErrTokenSuperseded is returned when a heartbeat fails its CAS check because
	// the lock row is missing, expired, released, or owned by a newer token.
	ErrTokenSuperseded = errors.New("heartbeat failed: lock row missing or token superseded")

	// ErrLeaseExpired is returned when ClockBound indicates the local lease window
	// has reached or passed its safe expiry boundary.
	ErrLeaseExpired = errors.New("spindle: lease expired")

	// ErrInvalidTableName is returned when the configured lock table name is invalid.
	ErrInvalidTableName = errors.New("spindle: table name must match [a-zA-Z_][a-zA-Z0-9_]*")

	// ErrNilDB is returned by Run if no database handle was supplied to New.
	ErrNilDB = errors.New("spindle: nil sql.DB client")
)

var validTableName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// LeaderState represents the state of the lock passed to the leader callback.
type LeaderState struct {
	Data   any   // arbitrary data passed via WithLeaderCallback
	Leader bool  // true if the current node is the leader
	Token  int64 // the monotonic fencing token of the current lock (0 when not leader)
}

// LeaderCallback is the function signature for the leader callback.
// IMPORTANT: This callback must not block.
type LeaderCallback func(ctx context.Context, state LeaderState)

type Option interface {
	Apply(*Lock)
}

type withId string

func (w withId) Apply(o *Lock) { o.id = string(w) }

// WithId sets this instance's unique id.
func WithId(v string) Option { return withId(v) }

type withDuration int64

func (w withDuration) Apply(o *Lock) { o.duration = int64(w) }

// WithDuration sets the locker's lease duration in seconds. Minimum is 5s.
func WithDuration(v int64) Option { return withDuration(v) }

type withLeaderCallback struct {
	d any
	h LeaderCallback
}

func (w withLeaderCallback) Apply(o *Lock) {
	o.cbLeaderData = w.d
	o.cbLeader = w.h
}

// WithLeaderCallback sets the node's callback function when a leader is
// selected (or deselected). When Leader is true, the provided context is
// cancelled when leadership is lost. Use Token as a monotonic fencing token
// for downstream writes.
func WithLeaderCallback(d any, h LeaderCallback) Option {
	return withLeaderCallback{d, h}
}

type withEnsureTable bool

func (w withEnsureTable) Apply(o *Lock) { o.ensureTable = bool(w) }

// WithEnsureTable configures Run to execute CREATE TABLE IF NOT EXISTS for
// the lock table before entering the lock loop. CREATE privileges required.
func WithEnsureTable(v bool) Option { return withEnsureTable(v) }

type withClock struct{ c Clock }

func (w withClock) Apply(o *Lock) { o.clock = w.c }

// WithClock overrides the default AWS ClockBound client. Intended for unit and
// integration tests (or custom ClockBound bindings); production AWS builds
// default to the native ClockBound FFI client and fail closed if unavailable.
func WithClock(c Clock) Option { return withClock{c} }

type withLogger struct{ l *log.Logger }

func (w withLogger) Apply(o *Lock) { o.logger = w.l }

// WithLogger sets the locker's logger object.
func WithLogger(v *log.Logger) Option { return withLogger{v} }

type withDebug bool

func (w withDebug) Apply(o *Lock) { o.debug = bool(w) }

// WithDebug enables verbose per-iteration logging.
func WithDebug(v bool) Option { return withDebug(v) }

type Lock struct {
	db           *sql.DB
	clock        Clock
	table        string
	name         string
	id           string
	duration     int64 // lease duration in seconds
	ensureTable  bool
	iter         atomic.Int64
	tok          atomic.Int64
	leaseUntilNs atomic.Int64
	logger       *log.Logger
	debug        bool
	active       atomic.Int32

	cbLeader     LeaderCallback
	cbLeaderData any
}

// Run starts the main lock loop which can be cancelled using the input context.
// If done is non-nil, a nil or error value is sent when the loop exits.
func (l *Lock) Run(ctx context.Context, done chan error) {
	sendDone := func(err error) {
		if done != nil {
			select {
			case done <- err:
			default:
			}
		}
	}

	if l.db == nil {
		sendDone(ErrNilDB)
		return
	}

	if err := l.ensureLockTable(ctx); err != nil {
		sendDone(err)
		return
	}

	clock := l.clock
	ownsClock := false
	if clock == nil {
		var err error
		clock, err = newDefaultClock()
		if err != nil {
			sendDone(err)
			return
		}
		ownsClock = true
	}

	l.active.Store(1)
	leaseDuration := time.Second * time.Duration(l.duration)

	type cbEvent struct {
		leader bool
		token  int64
		ctx    context.Context
	}

	cbChIn := make(chan cbEvent)
	cbChOut := make(chan cbEvent)

	var wgSend sync.WaitGroup
	wgSend.Add(1)
	go func() {
		defer wgSend.Done()
		defer close(cbChOut)
		var q []cbEvent
		inCh := cbChIn
		for {
			if len(q) == 0 {
				if inCh == nil {
					return
				}
				ev, ok := <-inCh
				if !ok {
					return
				}
				q = append(q, ev)
			} else {
				select {
				case ev, ok := <-inCh:
					if !ok {
						inCh = nil
					} else {
						q = append(q, ev)
					}
				case cbChOut <- q[0]:
					q = q[1:]
				}
			}
		}
	}()

	var wgCb sync.WaitGroup
	wgCb.Add(1)
	go func() {
		defer wgCb.Done()
		for ev := range cbChOut {
			if l.cbLeader != nil {
				l.cbLeader(ev.ctx, LeaderState{
					Data:   l.cbLeaderData,
					Leader: ev.leader,
					Token:  ev.token,
				})
			}
		}
	}()

	var leaderCancel context.CancelFunc

	leaderCallback := func(state int) {
		var evCtx context.Context
		var tok int64
		if state == 1 {
			evCtx, leaderCancel = context.WithCancel(ctx)
			tok = l.token()
		} else {
			if leaderCancel != nil {
				leaderCancel()
				leaderCancel = nil
			}
			evCtx = context.Background()
			tok = 0
		}

		if l.cbLeader == nil {
			return
		}

		cbChIn <- cbEvent{state == 1, tok, evCtx}
	}

	go func() {
		defer func() {
			l.active.Store(0)
			if ownsClock {
				clock.Close()
			}
			close(cbChIn)
			wgSend.Wait()
			wgCb.Wait()
			sendDone(nil)
		}()

		timer := time.NewTimer(0)
		defer timer.Stop()

		// Scale the latency buffer dynamically based on lease duration.
		// For a 10s lease, floor is 500ms. For a 5s lease, floor is 250ms.
		bufferFloor := max(50*time.Millisecond, leaseDuration/20)
		bufferCeil := leaseDuration / 3
		var avgLatency time.Duration
		buffer := bufferFloor
		var expire time.Duration
		var leader bool
		var wasLeader bool
		firstRun := true
		var remaining time.Duration

		for {
			select {
			case <-ctx.Done():
				l.active.Store(0)
				if leader {
					if leaderCancel != nil {
						leaderCancel()
						leaderCancel = nil
					}
					l.release()
					l.setToken(0)
					l.setLeaseUntil(0)
					leaderCallback(0)
				}
				return
			case <-timer.C:
			}

			l.iter.Add(1)
			start := time.Now()

			var err error
			if leader {
				cbNow, cbErr := safeNow(clock)
				if cbErr != nil {
					err = cbErr
					leader = false
					l.setToken(0)
					l.setLeaseUntil(0)
					remaining = 0
					l.logger.Printf("clockbound failed, dropping leadership: %v", cbErr)
				} else {
					remainingSafe := time.Duration(l.leaseUntil()-cbNow.Latest.UnixNano()) - buffer
					if remainingSafe <= 0 {
						err = ErrLeaseExpired
						leader = false
						l.setToken(0)
						l.setLeaseUntil(0)
						remaining = 0
					} else {
						hbTimeout := max(remainingSafe, 100*time.Millisecond)
						hbCtx, hbCancel := context.WithTimeout(ctx, hbTimeout)
						err = l.heartbeat(hbCtx, clock, leaseDuration, buffer)
						hbCancel()

						if err != nil {
							if errors.Is(err, ErrTokenSuperseded) ||
								errors.Is(err, ErrLeaseExpired) ||
								errors.Is(err, ErrClockUnsynchronized) {
								leader = false
								l.setToken(0)
								l.setLeaseUntil(0)
								remaining = 0
							} else {
								// Transient DB/network error: drop leadership if our safe
								// ClockBound lease window is exhausted or clock fails.
								cbCheck, chkErr := safeNow(clock)
								if chkErr != nil ||
									cbCheck.Latest.UnixNano()+buffer.Nanoseconds() >= l.leaseUntil() {
									leader = false
									l.setToken(0)
									l.setLeaseUntil(0)
									remaining = 0
								}
							}
						}
					}
				}
			} else {
				leader, remaining, err = l.attemptLeader(ctx, clock, leaseDuration, buffer)
			}

			// Update latency-derived safety buffer.
			latency := time.Since(start)
			if avgLatency == 0 {
				avgLatency = latency
			} else {
				avgLatency = time.Duration(float64(avgLatency)*0.7 + float64(latency)*0.3)
			}

			buffer = max(avgLatency*3, bufferFloor)
			buffer = min(buffer, bufferCeil)

			// Re-verify remaining ClockBound safe lease time BEFORE firing callbacks
			// or arming the sleep timer so a leader never sleeps past expiry.
			var leaderRem time.Duration
			if leader {
				cbPost, postErr := safeNow(clock)
				if postErr != nil {
					l.logger.Printf("clockbound post-check failed, dropping leadership: %v", postErr)
					leader = false
					l.setToken(0)
					l.setLeaseUntil(0)
					remaining = 0
				} else {
					leaderRem = time.Duration(l.leaseUntil()-cbPost.Latest.UnixNano()) - buffer
					if leaderRem <= 0 {
						leader = false
						l.setToken(0)
						l.setLeaseUntil(0)
						remaining = 0
					}
				}
			}

			if leader != wasLeader || firstRun {
				if leader {
					leaderCallback(1)
				} else {
					leaderCallback(0)
				}

				wasLeader = leader
				firstRun = false
			}

			if leader {
				if err != nil {
					expire = min(max(buffer, leaseDuration/4), max(leaderRem/2, 50*time.Millisecond))
				} else {
					expire = (leaseDuration / 2) - time.Since(start) - buffer
					if expire <= 0 {
						expire = buffer
					}
				}
				// Never sleep past the remaining ClockBound safe window.
				if expire > leaderRem {
					expire = leaderRem
				}
				if expire <= 0 {
					expire = time.Millisecond
				}
			} else {
				if err != nil && remaining == 0 {
					expire = buffer
				} else {
					expire = remaining
				}

				// Add jitter by up to ~15% of the lease to prevent thundering herd.
				jitter := time.Duration(rand.Int63n(int64(max(1, leaseDuration/7))))
				expire += jitter
				expire -= buffer
				if expire <= 0 {
					expire = buffer
				}
			}

			timer.Reset(expire)

			if l.debug {
				me := "not me"
				if leader {
					me = "me"
				}

				l.logger.Printf("expire=%v, buffer=%v, leader active (%v) (%v)", expire, buffer, me, l.Iterations())
				l.logger.Printf("round %v took %v", l.Iterations(), time.Since(start))
			}
		}
	}()
}

// Duration returns the lease duration in seconds.
func (l *Lock) Duration() int64 { return l.duration }

// Iterations returns the number of iterations done by the main loop.
func (l *Lock) Iterations() int64 { return l.iter.Load() }

// Active reports whether the main lock loop is running.
func (l *Lock) Active() bool { return l.active.Load() == 1 }

// Client returns the SQL client.
func (l *Lock) Client() *sql.DB { return l.db }

// Id returns the unique id for this instance.
func (l *Lock) Id() string { return l.id }

func (l *Lock) token() int64 { return l.tok.Load() }

func (l *Lock) setToken(v int64) { l.tok.Store(v) }

func (l *Lock) leaseUntil() int64 { return l.leaseUntilNs.Load() }

func (l *Lock) setLeaseUntil(v int64) { l.leaseUntilNs.Store(v) }

func safeNow(clock Clock) (ClockReading, error) {
	r, err := clock.Now()
	if err != nil {
		return ClockReading{}, err
	}
	if r.Status != ClockStatusSynchronized {
		return ClockReading{}, fmt.Errorf("%w: status=%s", ErrClockUnsynchronized, r.Status)
	}
	if r.Earliest.IsZero() || r.Latest.IsZero() || r.Earliest.After(r.Latest) {
		return ClockReading{}, fmt.Errorf("%w: invalid bounds [%v, %v]", ErrClockUnsynchronized, r.Earliest, r.Latest)
	}
	return r, nil
}

// attemptLeader tries to acquire or take over the lock.
// Returns (isLeader, remainingLeaseIfHeld, error).
func (l *Lock) attemptLeader(ctx context.Context, clock Clock, leaseDuration, buffer time.Duration) (bool, time.Duration, error) {
	// Lock-free read-only pre-check to avoid write contention / thundering herd.
	cb0, err := safeNow(clock)
	if err != nil {
		return false, 0, err
	}

	var preQ strings.Builder
	fmt.Fprintf(&preQ, "SELECT owner, token, lease_until FROM %s WHERE name = $1", l.table)

	var currentOwner string
	var currentToken int64
	var currentLeaseUntil int64
	err = l.db.QueryRowContext(ctx, preQ.String(), l.name).Scan(&currentOwner, &currentToken, &currentLeaseUntil)
	if err == nil {
		earliestNs := cb0.Earliest.UnixNano()
		if currentOwner != l.id && earliestNs < currentLeaseUntil {
			rem := time.Duration(currentLeaseUntil - earliestNs)
			return false, rem, fmt.Errorf("lock held by %s", currentOwner)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, 0, err
	}

	// Single atomic statement to acquire or take over the lock.
	// PostgreSQL's own server clock is never consulted; expiry is evaluated strictly
	// against ClockBound's Earliest bound (earliest <= T_real).
	l.logger.Printf("get lock for %v/%v", l.table, l.name)
	cb1, err := safeNow(clock)
	if err != nil {
		return false, 0, err
	}

	earliestNs := cb1.Earliest.UnixNano()
	newLeaseUntil := cb1.Latest.UnixNano() + leaseDuration.Nanoseconds()

	var upsertQ strings.Builder
	fmt.Fprintf(&upsertQ, "INSERT INTO %s (name, owner, token, lease_until) ", l.table)
	fmt.Fprintf(&upsertQ, "VALUES ($1, $2, 1, $3) ")
	fmt.Fprintf(&upsertQ, "ON CONFLICT (name) DO UPDATE ")
	fmt.Fprintf(&upsertQ, "SET owner = EXCLUDED.owner, ")
	fmt.Fprintf(&upsertQ, "token = %s.token + 1, ", l.table)
	fmt.Fprintf(&upsertQ, "lease_until = EXCLUDED.lease_until ")
	fmt.Fprintf(&upsertQ, "WHERE %s.owner = EXCLUDED.owner ", l.table)
	fmt.Fprintf(&upsertQ, "OR %s.lease_until <= $4 ", l.table)
	fmt.Fprintf(&upsertQ, "RETURNING token")

	var newToken int64
	err = l.db.QueryRowContext(ctx, upsertQ.String(), l.name, l.id, newLeaseUntil, earliestNs).Scan(&newToken)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, 0, fmt.Errorf("lock held by another node")
		}
		l.logger.Printf("acquire failed: %v", err)
		return false, 0, err
	}

	// Verify via ClockBound after the RPC returns that the lease has not already
	// been consumed by a slow network round-trip or pause.
	cbAfter, err := safeNow(clock)
	if err != nil {
		l.setToken(0)
		l.setLeaseUntil(0)
		return false, 0, err
	}
	if cbAfter.Latest.UnixNano()+buffer.Nanoseconds() >= newLeaseUntil {
		l.setToken(0)
		l.setLeaseUntil(0)
		return false, 0, ErrLeaseExpired
	}

	l.setToken(newToken)
	l.setLeaseUntil(newLeaseUntil)
	l.logger.Printf("got the lock with token %v", newToken)
	return true, 0, nil
}

func (l *Lock) heartbeat(ctx context.Context, clock Clock, leaseDuration, buffer time.Duration) error {
	cb0, err := safeNow(clock)
	if err != nil {
		return err
	}
	if cb0.Latest.UnixNano()+buffer.Nanoseconds() >= l.leaseUntil() {
		return ErrLeaseExpired
	}

	earliestNs := cb0.Earliest.UnixNano()
	newLeaseUntil := cb0.Latest.UnixNano() + leaseDuration.Nanoseconds()

	var q strings.Builder
	fmt.Fprintf(&q, "UPDATE %s ", l.table)
	fmt.Fprintf(&q, "SET token = token + 1, lease_until = $1 ")
	fmt.Fprintf(&q, "WHERE name = $2 ")
	fmt.Fprintf(&q, "AND owner = $3 ")
	fmt.Fprintf(&q, "AND token = $4 ")
	fmt.Fprintf(&q, "AND lease_until > $5 ")
	fmt.Fprintf(&q, "RETURNING token")

	var newToken int64
	err = l.db.QueryRowContext(ctx, q.String(), newLeaseUntil, l.name, l.id, l.token(), earliestNs).Scan(&newToken)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			l.logger.Printf("heartbeat failed: id=%v, err=%v", l.id, ErrTokenSuperseded)
			return ErrTokenSuperseded
		}
		l.logger.Printf("heartbeat failed: id=%v, err=%v", l.id, err)
		return err
	}

	l.setToken(newToken)

	// Confirm the renewed lease is still safely unexpired after the DB round-trip.
	cbAfter, err := safeNow(clock)
	if err != nil {
		l.setLeaseUntil(0)
		return err
	}
	if cbAfter.Latest.UnixNano()+buffer.Nanoseconds() >= newLeaseUntil {
		l.setLeaseUntil(0)
		return ErrLeaseExpired
	}

	l.setLeaseUntil(newLeaseUntil)
	return nil
}

// release gracefully yields the lock by expiring lease_until in place while
// advancing token so fencing token monotonicity is strictly preserved.
func (l *Lock) release() {
	tok := l.token()
	if tok == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var q strings.Builder
	fmt.Fprintf(&q, "UPDATE %s ", l.table)
	fmt.Fprintf(&q, "SET lease_until = 0, token = token + 1 ")
	fmt.Fprintf(&q, "WHERE name = $1 ")
	fmt.Fprintf(&q, "AND owner = $2 ")
	fmt.Fprintf(&q, "AND token = $3")

	if _, err := l.db.ExecContext(ctx, q.String(), l.name, l.id, tok); err != nil {
		l.logger.Printf("release failed: %v", err)
	}
}

func (l *Lock) ensureLockTable(ctx context.Context) error {
	if !l.ensureTable {
		return nil
	}

	var ddl strings.Builder
	fmt.Fprintf(&ddl, "CREATE TABLE IF NOT EXISTS %s (", l.table)
	fmt.Fprintf(&ddl, "name TEXT PRIMARY KEY,")
	fmt.Fprintf(&ddl, "owner TEXT NOT NULL,")
	fmt.Fprintf(&ddl, "token BIGINT NOT NULL,")
	fmt.Fprintf(&ddl, "lease_until BIGINT NOT NULL")
	fmt.Fprintf(&ddl, ")")

	if _, err := l.db.ExecContext(ctx, ddl.String()); err != nil {
		return fmt.Errorf("spindle: failed to ensure lock table %s: %w", l.table, err)
	}

	return nil
}

// New returns a lock object with a default of 10s lease duration.
func New(db *sql.DB, table, name string, o ...Option) (*Lock, error) {
	if !validTableName.MatchString(table) {
		return nil, ErrInvalidTableName
	}

	lock := &Lock{
		db:       db,
		table:    table,
		name:     name,
		id:       uuid.New().String(),
		duration: 10,
	}

	for _, opt := range o {
		opt.Apply(lock)
	}

	if lock.logger == nil {
		prefix := fmt.Sprintf("[spindle/%v] ", lock.id)
		lock.logger = log.New(os.Stdout, prefix, log.LstdFlags)
	}

	if lock.duration < 5 {
		lock.logger.Println("setting duration to 5s (minimum)")
		lock.duration = 5 // minimum
	}

	return lock, nil
}
