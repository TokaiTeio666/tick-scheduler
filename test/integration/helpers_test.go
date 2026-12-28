//go:build integration

package integration

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"

	"github.com/TokaiTeio666/tick-scheduler/internal/store"
	"github.com/TokaiTeio666/tick-scheduler/internal/store/postgres"
)

type env struct {
	pool   *pgxpool.Pool
	store  *postgres.Store
	client *clientv3.Client
	prefix string
}

func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TICK_TEST_PG_DSN")
	if dsn == "" {
		dsn = os.Getenv("TICK_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TICK_TEST_PG_DSN not set; skipping integration test")
	}
	return dsn
}

func testEtcd(t *testing.T) string {
	t.Helper()
	ep := os.Getenv("TICK_TEST_ETCD_ENDPOINT")
	if ep == "" {
		t.Skip("TICK_TEST_ETCD_ENDPOINT not set; skipping integration test")
	}
	return ep
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newEnv connects to the real PostgreSQL + etcd from the environment, applies
// migrations, truncates all tables and returns a helper env.
func newEnv(t *testing.T) *env {
	t.Helper()
	dsn := testDSN(t)
	endpoint := testEtcd(t)
	ctx := context.Background()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Fatalf("ping postgres: %v", err)
	}
	if err := store.Migrate(ctx, pool, nil); err != nil {
		pool.Close()
		t.Fatalf("migrate: %v", err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE audit_events, attempts, executions, schedules RESTART IDENTITY CASCADE`); err != nil {
		pool.Close()
		t.Fatalf("truncate: %v", err)
	}

	cli, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 5 * time.Second, Logger: zap.NewNop()})
	if err != nil {
		pool.Close()
		t.Fatalf("etcd client: %v", err)
	}
	prefix := fmt.Sprintf("/tick-test/%s/%d/", sanitize(t.Name()), time.Now().UnixNano())

	e := &env{pool: pool, store: postgres.New(pool), client: cli, prefix: prefix}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = cli.Delete(c, prefix, clientv3.WithPrefix())
		_ = cli.Close()
		pool.Close()
	})
	return e
}

func sanitize(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r == '/' || r == ' ' {
			r = '_'
		}
		out = append(out, r)
	}
	return string(out)
}

func pickAlways(id string) postgres.WorkerPicker {
	return func(int64) (string, bool) { return id, true }
}

func waitUntil(t *testing.T, timeout, interval time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if fn() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
		time.Sleep(interval)
	}
}
