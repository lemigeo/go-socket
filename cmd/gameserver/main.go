// Command gameserver runs the game server that gateways connect to. On start
// it registers its name, IP and room capacity in Redis.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/go-sql-driver/mysql" // registers the "mysql" driver for the stores
	"github.com/lemigeo/go-socket/games"
	"github.com/lemigeo/go-socket/games/sanctum"
	"github.com/lemigeo/go-socket/internal/gamehost"
	"github.com/lemigeo/go-socket/internal/redis"
	"github.com/lemigeo/go-socket/internal/registry"
	"github.com/lemigeo/go-socket/internal/store"
)

func main() {
	var (
		gameName = flag.String("game", "sandbox", "the game this server runs: "+strings.Join(games.Names(), ", "))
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
		dsn      = flag.String("dsn", os.Getenv("GAME_DSN"), "MySQL DSN of the database the games keep their data in: sanctum's characters, maps and logs, and the lobby's room table, whose rooms are closed when their game is over (default: $GAME_DSN; empty: kept in this process only, for development)")

		sWait     = flag.Duration("sanctum-wait", 30*time.Second, "sanctum: how long a room waits for its creator to start the game")
		sPlace    = flag.Duration("sanctum-place", 20*time.Second, "sanctum: time to choose the start cells")
		sTurn     = flag.Duration("sanctum-turn", envDuration("SANCTUM_TURN", 10*time.Second), "sanctum: one character's turn (default: $SANCTUM_TURN, e.g. 30s, else 10s); 0 has no time limit (the game waits until the character acts, the game time still ends the game)")
		sGame     = flag.Duration("sanctum-time", 3*time.Minute, "sanctum: how long a game is played")
		sBotWait  = flag.Duration("sanctum-bot-wait", time.Minute, "sanctum: bots fill a room that still has seats this long after the room was made; 0 turns bots off")
		sBotFill  = flag.Int("sanctum-bot-fill", 0, "sanctum: fill the room with bots up to this many characters in all (0: up to the room's size)")
		sBotThink = flag.Duration("sanctum-bot-think", time.Second, "sanctum: how long a bot waits before it plays its turn")
		sMoney    = flag.Int64("sanctum-reward", 100, "sanctum: game money for every character that is alive at the end; 0 gives none")
		debug     = flag.Bool("debug", false, "verbose logging")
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

	// Database work (the games' stores, closing the lobby's rooms) runs on one
	// worker, in the order it was queued, so a game's rewards are written
	// before its room is closed.
	worker := store.NewWorker(4096, log)
	run := func(job func(ctx context.Context)) {
		if !worker.Submit(job) {
			log.Warn("database queue full: running a job on its own goroutine")
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				job(ctx)
			}()
		}
	}
	var (
		sanctumStore sanctum.Store // nil selects the in-memory store
		rooms        store.Rooms   // nil: closed rooms are not written anywhere
	)
	if *dsn != "" {
		ss, err := sanctum.OpenMySQL(ctx, *dsn)
		if err != nil {
			log.Error("cannot open database", "err", err)
			os.Exit(1)
		}
		defer ss.Close()
		rs, err := store.OpenMySQL(ctx, *dsn)
		if err != nil {
			log.Error("cannot open database", "err", err)
			os.Exit(1)
		}
		defer rs.Close()
		sanctumStore, rooms = ss, rs
		log.Info("game store: MySQL")
	} else {
		log.Warn("no -dsn / $GAME_DSN: characters, maps and logs are kept in this process only, and rooms of the lobby's table are not closed when a game is over")
	}

	turnTime := *sTurn
	switch {
	case turnTime < 0:
		log.Error("-sanctum-turn must not be negative", "value", turnTime)
		os.Exit(2)
	case turnTime == 0:
		turnTime = sanctum.NoTurnLimit
	}
	sanctumCfg := sanctum.Config{
		Store:     sanctumStore,
		Run:       run,
		WaitTime:  *sWait,
		PlaceTime: *sPlace,
		TurnTime:  turnTime,
		GameTime:  *sGame,
		Reward:    *sMoney,
		Bot:       sanctum.BotConfig{Wait: *sBotWait, Fill: *sBotFill, Think: *sBotThink}, // level 1 bots (BotConfig.Pick)
	}
	if err := sanctumCfg.Validate(); err != nil {
		log.Error("bad sanctum settings", "err", err)
		os.Exit(2)
	}
	g, ok := games.New(*gameName, games.Options{Sanctum: sanctumCfg})
	if !ok {
		log.Error("unknown game", "game", *gameName, "games", games.Names())
		os.Exit(1)
	}

	var workerDone sync.WaitGroup
	workerDone.Add(1)
	go func() { defer workerDone.Done(); worker.Run(ctx) }()

	var onRoomClose func(roomID string)
	if rooms != nil {
		onRoomClose = func(roomID string) {
			id, err := strconv.ParseUint(roomID, 10, 64)
			if err != nil {
				return
			}
			run(func(ctx context.Context) {
				if err := rooms.Finish(ctx, id); err != nil {
					log.Error("cannot close the room in the database", "room", roomID, "err", err)
				}
			})
		}
	}

	srv := gamehost.NewServer(gamehost.Config{
		Game:           g,
		ListenAddr:     *listen,
		TickRate:       *tick,
		MaxRoomPlayers: *maxRoom,
		MaxRooms:       *maxRooms,
		ReserveTTL:     *reserve,
		OnRoomClose:    onRoomClose,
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
	workerDone.Wait() // the queued database jobs are written before the process ends
	log.Info("shut down")
}

// envInt reads an integer from the environment; unset or invalid gives 0.
// envDuration reads a duration such as "30s" from the environment ("0" is
// zero). An empty or unusable value gives def, so a typo cannot stop the server.
func envDuration(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	if v == "0" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ignoring %s=%q: %v\n", key, v, err)
		return def
	}
	return d
}

func envInt(key string) int {
	n, _ := strconv.Atoi(os.Getenv(key))
	return n
}
