package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/flowerinthenight/spindle-cb"
	_ "github.com/jackc/pgx/v5/stdlib"
)

func main() {
	dbstr := flag.String("db", "", "PostgreSQL connection string")
	table := flag.String("table", "locktable", "table name")
	name := flag.String("name", "mylock", "lock name")
	dbg := flag.Bool("dbg", false, "enable verbose debug logging")
	flag.Parse()

	db, err := sql.Open("pgx", *dbstr)
	if err != nil {
		log.Println("Open failed:", err)
		return
	}
	defer db.Close()

	if err := db.Ping(); err != nil {
		log.Println("Ping failed:", err)
		return
	}
	log.Println("PING!")

	ctx := context.Background()
	quit, cancel := context.WithCancel(ctx)
	id := fmt.Sprintf("node-%d", os.Getpid())

	lock, err := spindle.New(
		db,
		*table,
		*name,
		spindle.WithId(id),
		spindle.WithDuration(10),
		spindle.WithEnsureTable(true),
		spindle.WithDebug(*dbg),
		spindle.WithLeaderCallback(nil, func(lctx context.Context, state spindle.LeaderState) {
			if !state.Leader {
				log.Printf("[%s] lost leadership, stopping work", id)
				return
			}

			log.Printf("[%s] selected as leader, token: %d", id, state.Token)

			// Do leader work using lctx; cancelled when leadership is lost.
			// Use state.Token as a monotonic fencing token for downstream writes.
			go func() {
				ticker := time.NewTicker(2 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-lctx.Done():
						log.Printf("[%s] leader context cancelled", id)
						return
					case <-ticker.C:
						log.Printf("[%s] doing leader work (token=%d)", id, state.Token)
					}
				}
			}()
		}),
	)
	if err != nil {
		log.Println(err)
		return
	}

	done := make(chan error, 1)
	lock.Run(quit, done)

	go func() {
		sigch := make(chan os.Signal, 1)
		signal.Notify(sigch, syscall.SIGINT, syscall.SIGTERM)
		<-sigch
		cancel() // triggers graceful lock release if this node is the leader
	}()

	if err := <-done; err != nil {
		log.Println(err)
	}

	log.Printf("[%s] shut down", id)
}
