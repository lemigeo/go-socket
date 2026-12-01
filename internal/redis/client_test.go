package redis_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/internal/redis"
	"github.com/lemigeo/go-socket/internal/redis/redistest"
)

func start(t *testing.T) *redistest.Server {
	t.Helper()
	srv, err := redistest.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	return srv
}

func TestCommandsAndReplyTypes(t *testing.T) {
	srv := start(t)
	c := redis.New(redis.Config{Addr: srv.Addr()})
	defer c.Close()
	ctx := context.Background()

	if err := c.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	// Arguments with spaces, non-ASCII text and empty strings survive the encoding.
	n, err := c.Do(ctx, "HSET", "user:1", "name", "한글 값 with spaces", "empty", "")
	if err != nil || n != int64(2) {
		t.Fatalf("HSET = %v, %v", n, err)
	}
	if h := srv.Hash("user:1"); h["name"] != "한글 값 with spaces" || h["empty"] != "" || len(h) != 2 {
		t.Fatalf("stored %v", h)
	}
	if n, _ := c.Do(ctx, "DEL", "user:1"); n != int64(1) {
		t.Fatalf("DEL = %v", n)
	}
}

func TestErrorRepliesKeepTheConnectionUsable(t *testing.T) {
	srv := start(t)
	c := redis.New(redis.Config{Addr: srv.Addr(), PoolSize: 1})
	defer c.Close()
	ctx := context.Background()

	_, err := c.Do(ctx, "NOSUCHCOMMAND")
	var re redis.Error
	if !errors.As(err, &re) {
		t.Fatalf("want a redis.Error, got %v", err)
	}
	if err := c.Ping(ctx); err != nil {
		t.Fatalf("connection unusable after an error reply: %v", err)
	}
}

func TestAuth(t *testing.T) {
	srv := start(t)
	srv.SetPassword("s3cret")
	ctx := context.Background()

	bad := redis.New(redis.Config{Addr: srv.Addr(), Password: "wrong"})
	if err := bad.Ping(ctx); err == nil {
		t.Fatal("a wrong password was accepted")
	}
	good := redis.New(redis.Config{Addr: srv.Addr(), Password: "s3cret", DB: 2})
	defer good.Close()
	if err := good.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestUnreachableServerFailsFast(t *testing.T) {
	srv := start(t)
	addr := srv.Addr()
	srv.Close()
	c := redis.New(redis.Config{Addr: addr, DialTimeout: 500 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.Ping(ctx); err == nil {
		t.Fatal("expected an error")
	}
}

// A connection the server closed while it sat in the pool is replaced
// transparently.
func TestStalePooledConnectionIsRetried(t *testing.T) {
	srv := start(t)
	c := redis.New(redis.Config{Addr: srv.Addr(), PoolSize: 1})
	defer c.Close()
	ctx := context.Background()
	if err := c.Ping(ctx); err != nil { // leaves one idle connection
		t.Fatal(err)
	}
	srv.Close() // kills the listener only; restart on the same port below
	srv2 := restartOn(t, srv.Addr())
	defer srv2.Close()
	if _, err := c.Do(ctx, "HSET", "k", "f", "v"); err != nil {
		t.Fatalf("command after a server restart: %v", err)
	}
}

func restartOn(t *testing.T, addr string) *redistest.Server {
	t.Helper()
	srv, err := redistest.StartOn(addr)
	if err != nil {
		t.Skipf("cannot rebind %s: %v", addr, err)
	}
	return srv
}
