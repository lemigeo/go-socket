// Command gameserver runs the game server that gateways connect to. On start
// it registers its name, IP and room capacity in Redis.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/lemigeo/go-socket/internal/game"
	"github.com/lemigeo/go-socket/internal/redis"
	"github.com/lemigeo/go-socket/internal/registry"
)

func main() {
	var (
		listen   = flag.String("listen", ":9000", "internal address gateways connect to")
		tick     = flag.Int("tick", 20, "room simulation ticks per second")
		maxRoom  = flag.Int("max-room-players", 8, "upper bound for room capacity")
		maxRooms = flag.Int("max-rooms", 1000, "maximum number of concurrent rooms (registered in Redis as max_rooms)")
		name     = flag.String("name", os.Getenv("GAME_SERVER_NAME"), "this server's name in Redis (default: $GAME_SERVER_NAME, then the host name); unique per instance")
		ip       = flag.String("ip", os.Getenv("GAME_SERVER_IP"), "address registered in Redis for gateways (default: $GAME_SERVER_IP, then the listen host or this machine's first IPv4)")
		redisAdr = flag.String("redis", os.Getenv("REDIS_ADDR"), "Redis address host:port (default: $REDIS_ADDR; empty: nothing is registered)")
		redisPw  = flag.String("redis-password", os.Getenv("REDIS_PASSWORD"), "Redis password (default: $REDIS_PASSWORD)")
		redisDB  = flag.Int("redis-db", envInt("REDIS_DB"), "Redis database number (default: $REDIS_DB)")
		reserve  = flag.Duration("reserve-ttl", 30*time.Second, "how long an attendee may take to enter a room created for a game start")
		debug    = flag.Bool("debug", false, "verbose logging")
	)
	flag.Parse()

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var reg registry.Registry // nil selects the in-memory registry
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
		log.Warn("no -redis / $REDIS_ADDR: this server is not registered anywhere")
	}

	srv := game.NewServer(game.Config{
		ListenAddr:     *listen,
		TickRate:       *tick,
		MaxRoomPlayers: *maxRoom,
		MaxRooms:       *maxRooms,
		ReserveTTL:     *reserve,
		Name:           *name,
		AdvertiseIP:    *ip,
		Registry:       reg,
		Logger:         log,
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
