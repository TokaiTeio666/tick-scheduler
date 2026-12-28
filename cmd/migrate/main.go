// Command migrate applies SQL migrations. It is used locally and as the
// Argo CD PreSync hook Job in deploy/kustomize/base/migration-job.yaml.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TokaiTeio666/tick-scheduler/internal/store"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
}

func run() error {
	dsn := os.Getenv("TICK_DATABASE_URL")
	if dsn == "" {
		return fmt.Errorf("TICK_DATABASE_URL is required")
	}
	timeout := 60 * time.Second
	if v := os.Getenv("TICK_MIGRATE_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			timeout = d
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var lastErr error
	for {
		pool, err := pgxpool.New(ctx, dsn)
		if err == nil {
			if perr := pool.Ping(ctx); perr == nil {
				defer pool.Close()
				logf := func(format string, args ...any) { fmt.Printf(format+"\n", args...) }
				if err := store.Migrate(ctx, pool, logf); err != nil {
					return err
				}
				fmt.Println("migrations up to date")
				return nil
			} else {
				lastErr = perr
				pool.Close()
			}
		} else {
			lastErr = err
		}
		if ctx.Err() != nil {
			return fmt.Errorf("database not reachable within %s: %v", timeout, lastErr)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("database not reachable within %s: %v", timeout, lastErr)
		case <-time.After(500 * time.Millisecond):
		}
	}
}
