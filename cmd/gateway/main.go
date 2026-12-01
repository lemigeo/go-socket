// Command gateway terminates client TCP (protobuf) connections and relays
// messages to the lobby server and, once a game has started, to the game
// server that Redis names for the player.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/lemigeo/go-socket/internal/gateway"
	"github.com/lemigeo/go-socket/internal/redis"
	"github.com/lemigeo/go-socket/internal/registry"
)

func main() {
	var (
		listen   = flag.String("listen", ":7000", "public address for TCP clients")
		lobby    = flag.String("lobby", "127.0.0.1:9100", "lobby server address")
		redisAdr = flag.String("redis", os.Getenv("REDIS_ADDR"), "Redis address host:port (default: $REDIS_ADDR); the gateway finds game servers there. Empty: no game server can be found")
		redisPw  = flag.String("redis-password", os.Getenv("REDIS_PASSWORD"), "Redis password (default: $REDIS_PASSWORD)")
		redisDB  = flag.Int("redis-db", envInt("REDIS_DB"), "Redis database number (default: $REDIS_DB)")
		secret   = flag.String("secret", os.Getenv("GATEWAY_SECRET"), "HMAC secret for signed tokens (default: $GATEWAY_SECRET)")
		dev      = flag.Bool("dev", false, "INSECURE: treat LoginReq.token as the player ID instead of verifying it")
		debug    = flag.Bool("debug", false, "verbose logging")
	)
	flag.Parse()

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	var auth gateway.Authenticator
	switch {
	case *dev:
		log.Warn("dev auth enabled: any client can claim any player ID")
		auth = gateway.DevAuth{}
	case *secret != "":
		auth = gateway.HMACAuth{Secret: []byte(*secret)}
	default:
		log.Error("no authentication configured: set -secret (or $GATEWAY_SECRET), or pass -dev for local development")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var reg registry.Registry // nil selects an empty in-memory registry
	if *redisAdr != "" {
		r, err := registry.OpenRedis(ctx, redis.Config{Addr: *redisAdr, Password: *redisPw, DB: *redisDB})
		if err != nil {
			log.Error("cannot open Redis", "err", err)
			os.Exit(1)
		}
		defer r.Close()
		reg = r
		log.Info("registry: Redis", "addr", *redisAdr)
	} else {
		log.Warn("no -redis / $REDIS_ADDR: no game server can be found, so nobody can enter a game")
	}

	srv := gateway.New(gateway.Config{
		ListenAddr: *listen,
		LobbyAddr:  *lobby,
		Auth:       auth,
		Registry:   reg,
		Logger:     log,
	})
	if err := srv.Listen(); err != nil {
		log.Error("listen failed", "err", err)
		os.Exit(1)
	}

	if err := srv.Serve(ctx); err != nil {
		log.Error("server stopped", "err", err)
		os.Exit(1)
	}
	log.Info("shut down")
}

// envInt reads an integer from the environment; unset or invalid gives 0.
func envInt(key string) int {
	n, _ := strconv.Atoi(os.Getenv(key))
	return n
}
