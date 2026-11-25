// Command gameserver runs the game server that gateways connect to.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/lemigeo/go-socket/internal/game"
)

func main() {
	var (
		listen   = flag.String("listen", ":9000", "internal address gateways connect to")
		tick     = flag.Int("tick", 20, "room simulation ticks per second")
		maxRoom  = flag.Int("max-room-players", 8, "upper bound for room capacity")
		maxRooms = flag.Int("max-rooms", 1000, "maximum number of concurrent rooms")
		debug    = flag.Bool("debug", false, "verbose logging")
	)
	flag.Parse()

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	srv := game.NewServer(game.Config{
		ListenAddr:     *listen,
		TickRate:       *tick,
		MaxRoomPlayers: *maxRoom,
		MaxRooms:       *maxRooms,
		Logger:         log,
	})
	if err := srv.Listen(); err != nil {
		log.Error("listen failed", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := srv.Serve(ctx); err != nil {
		log.Error("server stopped", "err", err)
		os.Exit(1)
	}
	log.Info("shut down")
}
