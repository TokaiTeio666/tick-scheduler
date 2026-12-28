// Package config loads tick-scheduler configuration from environment variables.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Scheduler holds the configuration of the scheduler process.
type Scheduler struct {
	InstanceID              string
	DatabaseURL             string
	EtcdEndpoints           []string
	ElectionPrefix          string
	ElectionTTL             time.Duration
	WorkerKeyPrefix         string
	MaterializerConcurrency int
	MaterializerBatch       int
	MaterializerInterval    time.Duration
	RecoveryInterval        time.Duration
	RecoveryBatch           int
	AckTimeout              time.Duration
	DispatchBatch           int
	DispatchConcurrency     int
	DispatchInterval        time.Duration
	APIAddr                 string
}

// Worker holds the configuration of the worker process.
type Worker struct {
	InstanceID      string
	EtcdEndpoints   []string
	WorkerKeyPrefix string
	WorkerLeaseTTL  time.Duration
	GRPCAddr        string
	AdvertiseAddr   string
	MetricsAddr     string
}

// LoadScheduler reads scheduler configuration from the environment.
func LoadScheduler() (Scheduler, error) {
	c := Scheduler{
		InstanceID:              defaultInstanceID(),
		DatabaseURL:             os.Getenv("TICK_DATABASE_URL"),
		EtcdEndpoints:           splitList(os.Getenv("TICK_ETCD_ENDPOINTS")),
		ElectionPrefix:          envStr("TICK_ELECTION_PREFIX", "/tick-scheduler/election"),
		ElectionTTL:             envDur("TICK_ELECTION_TTL", 10*time.Second),
		WorkerKeyPrefix:         envStr("TICK_WORKER_KEY_PREFIX", "/tick-scheduler/workers/"),
		MaterializerConcurrency: envInt("TICK_MATERIALIZER_CONCURRENCY", 4),
		MaterializerBatch:       envInt("TICK_MATERIALIZER_BATCH", 200),
		MaterializerInterval:    envDur("TICK_MATERIALIZER_INTERVAL", 200*time.Millisecond),
		RecoveryInterval:        envDur("TICK_RECOVERY_INTERVAL", 1*time.Second),
		RecoveryBatch:           envInt("TICK_RECOVERY_BATCH", 100),
		AckTimeout:              envDur("TICK_ACK_TIMEOUT", 5*time.Second),
		DispatchBatch:           envInt("TICK_DISPATCH_BATCH", 100),
		DispatchConcurrency:     envInt("TICK_DISPATCH_CONCURRENCY", 64),
		DispatchInterval:        envDur("TICK_DISPATCH_INTERVAL", 50*time.Millisecond),
		APIAddr:                 envStr("TICK_API_ADDR", ":8080"),
	}
	if c.DatabaseURL == "" {
		return c, errors.New("TICK_DATABASE_URL is required")
	}
	if len(c.EtcdEndpoints) == 0 {
		return c, errors.New("TICK_ETCD_ENDPOINTS is required")
	}
	return c, c.validate()
}

func (c Scheduler) validate() error {
	if c.MaterializerConcurrency < 1 || c.MaterializerBatch < 1 || c.RecoveryBatch < 1 || c.DispatchBatch < 1 {
		return errors.New("batch sizes and concurrency must be >= 1")
	}
	if c.AckTimeout <= 0 || c.ElectionTTL <= 0 || c.RecoveryInterval <= 0 {
		return errors.New("timeouts and intervals must be > 0")
	}
	return nil
}

// LoadWorker reads worker configuration from the environment.
func LoadWorker() (Worker, error) {
	c := Worker{
		InstanceID:      defaultInstanceID(),
		EtcdEndpoints:   splitList(os.Getenv("TICK_ETCD_ENDPOINTS")),
		WorkerKeyPrefix: envStr("TICK_WORKER_KEY_PREFIX", "/tick-scheduler/workers/"),
		WorkerLeaseTTL:  envDur("TICK_WORKER_LEASE_TTL", 5*time.Second),
		GRPCAddr:        envStr("TICK_WORKER_GRPC_ADDR", ":9091"),
		AdvertiseAddr:   os.Getenv("TICK_WORKER_ADVERTISE_ADDR"),
		MetricsAddr:     envStr("TICK_METRICS_ADDR", ":9090"),
	}
	if len(c.EtcdEndpoints) == 0 {
		return c, errors.New("TICK_ETCD_ENDPOINTS is required")
	}
	if c.AdvertiseAddr == "" {
		c.AdvertiseAddr = c.GRPCAddr
		if strings.HasPrefix(c.AdvertiseAddr, ":") {
			c.AdvertiseAddr = "127.0.0.1" + c.AdvertiseAddr
		}
	}
	if c.WorkerLeaseTTL < time.Second {
		return c, fmt.Errorf("TICK_WORKER_LEASE_TTL must be >= 1s, got %s", c.WorkerLeaseTTL)
	}
	return c, nil
}

func defaultInstanceID() string {
	if id := os.Getenv("TICK_INSTANCE_ID"); id != "" {
		return id
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "tick"
	}
	b := make([]byte, 2)
	_, _ = rand.Read(b)
	return host + "-" + hex.EncodeToString(b)
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envDur(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}
