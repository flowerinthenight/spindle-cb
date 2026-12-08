package spindle

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func openPostgresTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("POSTGRES_DSN")
	if dsn == "" {
		t.Skip("POSTGRES_DSN is not set. Skipping PostgreSQL integration test.")
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("db.Ping failed: %v", err)
	}
	return db
}

func TestPostgresFailover(t *testing.T) {
	db := openPostgresTestDB(t)
	tableName := fmt.Sprintf("spindle_test_%d", time.Now().UnixNano()%1000000000)
	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf("DROP TABLE IF EXISTS %s", tableName))
	})

	ctx := context.Background()
	lockName := "my_test_lock"
	leaseDuration := int64(5)

	var mu sync.Mutex
	var leaderB bool
	var tokenA, tokenB int64

	nodeABecameLeader := make(chan struct{})
	nodeBBecameLeader := make(chan struct{})

	clkA := newFakeClock(2 * time.Millisecond)
	clkB := newFakeClock(2 * time.Millisecond)

	quitA, cancelA := context.WithCancel(ctx)
	defer cancelA()
	doneA := make(chan error, 1)

	var onceA sync.Once
	lockA, err := New(db, tableName, lockName,
		WithDuration(leaseDuration),
		WithId("node-A"),
		WithEnsureTable(true),
		WithClock(clkA),
		WithLogger(log.New(os.Stdout, "[Node-A] ", log.LstdFlags)),
		WithLeaderCallback(nil, func(lctx context.Context, state LeaderState) {
			if state.Leader {
				mu.Lock()
				tokenA = state.Token
				mu.Unlock()
				t.Logf("Node A is leader, token: %d", state.Token)
				onceA.Do(func() { close(nodeABecameLeader) })
			} else {
				t.Log("Node A lost leadership")
			}
		}),
	)
	if err != nil {
		t.Fatalf("Failed to create lockA: %v", err)
	}
	lockA.Run(quitA, doneA)

	select {
	case <-nodeABecameLeader:
	case <-time.After(10 * time.Second):
		t.Fatal("Node A did not become leader in time")
	}

	quitB, cancelB := context.WithCancel(ctx)
	defer cancelB()
	doneB := make(chan error, 1)

	var onceB sync.Once
	lockB, err := New(db, tableName, lockName,
		WithDuration(leaseDuration),
		WithId("node-B"),
		WithClock(clkB),
		WithLogger(log.New(os.Stdout, "[Node-B] ", log.LstdFlags)),
		WithLeaderCallback(nil, func(lctx context.Context, state LeaderState) {
			mu.Lock()
			leaderB = state.Leader
			if state.Leader {
				tokenB = state.Token
			}
			mu.Unlock()
			if state.Leader {
				t.Logf("Node B is leader, token: %d", state.Token)
				onceB.Do(func() { close(nodeBBecameLeader) })
			} else {
				t.Log("Node B lost leadership")
			}
		}),
	)
	if err != nil {
		t.Fatalf("Failed to create lockB: %v", err)
	}
	lockB.Run(quitB, doneB)

	time.Sleep(time.Duration(leaseDuration) * time.Second)

	mu.Lock()
	if leaderB {
		mu.Unlock()
		t.Fatal("Node B became leader while Node A is still active")
	}
	mu.Unlock()

	t.Log("Cancelling Node A...")
	cancelA()
	<-doneA

	select {
	case <-nodeBBecameLeader:
		t.Log("Failover successful: Node B became leader")
	case <-time.After(time.Duration(leaseDuration)*2*time.Second + 10*time.Second):
		t.Fatal("Node B did not become leader after Node A was cancelled")
	}

	mu.Lock()
	if tokenB <= tokenA {
		mu.Unlock()
		t.Fatalf("Expected strictly monotonic fencing token: tokenB=%d <= tokenA=%d", tokenB, tokenA)
	}
	mu.Unlock()

	cancelB()
	<-doneB
}

func TestPostgresTokenSuperseded(t *testing.T) {
	db := openPostgresTestDB(t)
	tableName := fmt.Sprintf("spindle_sup_%d", time.Now().UnixNano()%1000000000)
	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf("DROP TABLE IF EXISTS %s", tableName))
	})

	ctx := context.Background()
	lockName := "my_test_superseded_lock"
	leaseDuration := int64(5)
	clk := newFakeClock(2 * time.Millisecond)

	var mu sync.Mutex
	var leaderToken int64
	var nodeALostLeadership bool
	nodeALostChan := make(chan struct{})

	quitA, cancelA := context.WithCancel(ctx)
	defer cancelA()
	doneA := make(chan error, 1)

	lockA, err := New(db, tableName, lockName,
		WithDuration(leaseDuration),
		WithId("node-A"),
		WithEnsureTable(true),
		WithClock(clk),
		WithLogger(log.New(os.Stdout, "[Node-A] ", log.LstdFlags)),
		WithLeaderCallback(nil, func(lctx context.Context, state LeaderState) {
			mu.Lock()
			defer mu.Unlock()
			if state.Leader {
				leaderToken = state.Token
			} else if leaderToken > 0 && !nodeALostLeadership {
				nodeALostLeadership = true
				close(nodeALostChan)
			}
		}),
	)
	if err != nil {
		t.Fatalf("Failed to create lockA: %v", err)
	}
	lockA.Run(quitA, doneA)

	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		got := leaderToken > 0
		mu.Unlock()
		if got {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Node A did not become leader in time")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Simulate another process advancing the lock token in PostgreSQL.
	_, err = db.ExecContext(ctx,
		fmt.Sprintf("UPDATE %s SET owner = $1, token = token + 1, lease_until = $2 WHERE name = $3", tableName),
		"rogue-node", time.Now().Add(time.Minute).UnixNano(), lockName,
	)
	if err != nil {
		t.Fatalf("Failed to manually supersede token: %v", err)
	}

	select {
	case <-nodeALostChan:
		t.Log("Success: Node A lost leadership after its token was superseded")
	case <-time.After(time.Duration(leaseDuration)*time.Second + 3*time.Second):
		t.Fatal("Node A did not lose leadership in time after token was superseded")
	}

	cancelA()
	<-doneA
}
