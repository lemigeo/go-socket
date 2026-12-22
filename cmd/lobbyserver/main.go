// Command lobbyserver runs the lobby server: the place where logged-in
// players wait, and where rooms are listed, created and joined. The room list
// is kept in MySQL (see db/schema.sql), so several lobby servers can run at
// once, and each user's location (server type and name) goes to Redis. The
// game itself runs on the game server; gateways connect to both.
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

	_ "github.com/go-sql-driver/mysql" // registers the "mysql" driver for store.OpenMySQL

	"github.com/lemigeo/go-socket/internal/lobby"
	"github.com/lemigeo/go-socket/internal/redis"
	"github.com/lemigeo/go-socket/internal/registry"
	"github.com/lemigeo/go-socket/internal/store"
)

func main() {
	var (
		gameName = flag.String("game", "", "the game of this lobby's rooms: only game servers running it are asked for rooms (default: any game server). Run one lobby, with its own room table, per game")
		listen   = flag.String("listen", ":9100", "internal address gateways connect to")
		dsn      = flag.String("dsn", os.Getenv("LOBBY_DSN"), "MySQL DSN, e.g. user:pass@tcp(127.0.0.1:4406)/go_socket (default: $LOBBY_DSN; empty: a private in-memory room list, for development only)")
		maxRoom  = flag.Int("max-room-players", 8, "capacity of every room")
		roomWait = flag.Duration("room-wait", time.Minute, "how long a waiting room waits for players; then the lobby starts the game with whoever is there (the game server fills the empty seats with bots); 0: wait for the creator")
		listMax  = flag.Int("list-limit", 100, "most rooms returned by one room list")
		name     = flag.String("name", os.Getenv("LOBBY_SERVER_NAME"), "this server's name in Redis (default: $LOBBY_SERVER_NAME, then the host name); unique per instance")
		redisAdr = flag.String("redis", os.Getenv("REDIS_ADDR"), "Redis address host:port (default: $REDIS_ADDR; empty: user locations are kept in this process only)")
		redisPw  = flag.String("redis-password", os.Getenv("REDIS_PASSWORD"), "Redis password (default: $REDIS_PASSWORD)")
		redisDB  = flag.Int("redis-db", envInt("REDIS_DB"), "Redis database number (default: $REDIS_DB)")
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

	var rooms store.Rooms // nil selects the in-memory store
	if *dsn != "" {
		db, err := store.OpenMySQL(ctx, *dsn)
		if err != nil {
			log.Error("cannot open database", "err", err)
			os.Exit(1)
		}
		defer db.Close()
		rooms = db
		log.Info("room store: MySQL")
	} else {
		log.Warn("no -dsn / $LOBBY_DSN: rooms are kept in this process only and are not shared with other lobby servers")
	}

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
		log.Warn("no -redis / $REDIS_ADDR: user locations and room members are kept in this process only, and no game server can be found, so no game can start")
	}

	srv := lobby.NewServer(lobby.Config{
		ListenAddr:     *listen,
		Name:           *name,
		Game:           *gameName,
		MaxRoomPlayers: *maxRoom,
		RoomWait:       *roomWait,
		ListLimit:      *listMax,
		Rooms:          rooms,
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
