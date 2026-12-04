package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestRedisArtifactRecoveryStartsOfflineThenRecovers(t *testing.T) {
	store, err := newRecoveringRedisArtifactStore(defaultRedisArtifactConfig(), 4096)
	if err != nil {
		t.Fatal(err)
	}
	store.retryDelay = 10 * time.Millisecond
	fake := new(artifactRedisFake)
	backend := redisArtifactTestStore(fake)
	var attempts atomic.Int32
	store.dial = func(context.Context, redisArtifactConfig, int64) (artifactStore, error) {
		if attempts.Add(1) == 1 {
			return nil, errRedisArtifactUnavailable
		}
		return backend, nil
	}
	key := redisArtifactTestEntry().Key
	if _, err := store.Get(context.Background(), key); !errors.Is(err, errRedisArtifactUnavailable) {
		t.Fatal(err)
	}
	if _, err := store.Get(context.Background(), key); !errors.Is(err, errRedisArtifactUnavailable) || attempts.Load() != 1 {
		t.Fatalf("cooldown made another connection attempt: %v, %d", err, attempts.Load())
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := store.Get(context.Background(), key); !errors.Is(err, errArtifactMiss) || attempts.Load() != 2 {
		t.Fatalf("later request did not recover: %v, %d", err, attempts.Load())
	}
	if err := store.Put(context.Background(), redisArtifactTestEntry()); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil || fake.closes.Load() != 1 {
		t.Fatalf("recovered client was not closed: %v", err)
	}
	if err := store.Close(); err != nil || fake.closes.Load() != 1 {
		t.Fatalf("recovered client closed repeatedly: %v", err)
	}
}

func TestRedisArtifactRecoveryHasOneBoundedStarter(t *testing.T) {
	cfg := defaultRedisArtifactConfig()
	cfg.OperationTimeout = 20 * time.Millisecond
	store, err := newRecoveringRedisArtifactStore(cfg, 4096)
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	var attempts atomic.Int32
	store.dial = func(ctx context.Context, _ redisArtifactConfig, _ int64) (artifactStore, error) {
		attempts.Add(1)
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	result := make(chan error, 1)
	go func() { _, err := store.Get(context.Background(), redisArtifactTestEntry().Key); result <- err }()
	<-entered
	var workers sync.WaitGroup
	for range 16 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if _, err := store.Get(context.Background(), redisArtifactTestEntry().Key); !errors.Is(err, errRedisArtifactUnavailable) {
				t.Errorf("concurrent start: %v", err)
			}
		}()
	}
	workers.Wait()
	if err := <-result; !errors.Is(err, errRedisArtifactUnavailable) || attempts.Load() != 1 {
		t.Fatalf("starter budget classified as request timeout or retried: %v, %d", err, attempts.Load())
	}
	if _, err := store.Get(context.Background(), redisArtifactTestEntry().Key); !errors.Is(err, errRedisArtifactUnavailable) || attempts.Load() != 1 {
		t.Fatalf("timed-out starter did not enter cooldown: %v, %d", err, attempts.Load())
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRedisArtifactRecoveryCancellationAndConcurrentClose(t *testing.T) {
	store, err := newRecoveringRedisArtifactStore(defaultRedisArtifactConfig(), 4096)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	store.dial = func(context.Context, redisArtifactConfig, int64) (artifactStore, error) {
		t.Fatal("canceled request initiated Redis startup")
		return nil, nil
	}
	if _, err := store.Get(ctx, redisArtifactTestEntry().Key); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	fake := new(artifactRedisFake)
	store.dial = func(context.Context, redisArtifactConfig, int64) (artifactStore, error) {
		close(entered)
		<-release
		return redisArtifactTestStore(fake), nil
	}
	getDone := make(chan error, 1)
	go func() { _, err := store.Get(context.Background(), redisArtifactTestEntry().Key); getDone <- err }()
	<-entered
	closeDone := make(chan error, 1)
	go func() { closeDone <- store.Close() }()
	// Once Close marks the wrapper closed, a starter cannot publish its client.
	for {
		store.mu.Lock()
		closed := store.closed
		store.mu.Unlock()
		if closed {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	if err := <-getDone; !errors.Is(err, errRedisArtifactClosed) {
		t.Fatal(err)
	}
	if err := <-closeDone; err != nil || fake.closes.Load() != 1 {
		t.Fatalf("Close did not join starting client: %v, %d", err, fake.closes.Load())
	}
}

func TestRedisArtifactRecoveryDeleteValidatesAndUsesNamespace(t *testing.T) {
	store, err := newRecoveringRedisArtifactStore(defaultRedisArtifactConfig(), 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	key := redisArtifactTestEntry().Key
	var deleted []string
	fake := &artifactRedisFake{del: func(_ context.Context, keys ...string) *redis.IntCmd {
		deleted = append(deleted, keys...)
		return redis.NewIntResult(1, nil)
	}}
	store.dial = func(context.Context, redisArtifactConfig, int64) (artifactStore, error) {
		return redisArtifactTestStore(fake), nil
	}
	if err := store.Delete(t.Context(), "bad key"); !errors.Is(err, errInvalidArtifact) {
		t.Fatalf("invalid key deletion: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := store.Delete(ctx, key); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled deletion: %v", err)
	}
	if len(deleted) != 0 {
		t.Fatalf("invalid deletion reached Redis: %v", deleted)
	}
	if err := store.Delete(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 1 || deleted[0] != "test:artifact:"+key {
		t.Fatalf("deleted keys = %v", deleted)
	}
	fake.del = func(context.Context, ...string) *redis.IntCmd {
		return redis.NewIntResult(0, errors.New("connection closed"))
	}
	if err := store.Delete(t.Context(), key); !errors.Is(err, errRedisArtifactUnavailable) {
		t.Fatalf("backend failure deletion: %v", err)
	}
}
