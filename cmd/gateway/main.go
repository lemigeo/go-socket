// Command gateway terminates client TCP (protobuf) connections and relays game
// messages to the game server.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/lemigeo/go-socket/internal/gateway"
)

func main() {
	var (
		listen  = flag.String("listen", ":7000", "public address for TCP clients")
		backend = flag.String("backend", "127.0.0.1:9000", "game server address")
		secret  = flag.String("secret", os.Getenv("GATEWAY_SECRET"), "HMAC secret for signed tokens (default: $GATEWAY_SECRET)")
		dev     = flag.Bool("dev", false, "INSECURE: treat LoginReq.token as the player ID instead of verifying it")
		debug   = flag.Bool("debug", false, "verbose logging")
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

	srv := gateway.New(gateway.Config{
		ListenAddr:  *listen,
		BackendAddr: *backend,
		Auth:        auth,
		Logger:      log,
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
