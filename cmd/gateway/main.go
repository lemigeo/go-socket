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
	"strings"
	"syscall"

	_ "github.com/go-sql-driver/mysql"
	"github.com/lemigeo/go-socket/internal/gateway"
	"github.com/lemigeo/go-socket/internal/iam"
	"github.com/lemigeo/go-socket/internal/redis"
	"github.com/lemigeo/go-socket/internal/registry"
	"github.com/lemigeo/go-socket/internal/store"
)

func main() {
	var (
		listen   = flag.String("listen", ":7000", "public address for TCP clients")
		wsAddr   = flag.String("ws-listen", os.Getenv("GATEWAY_WS_LISTEN"), "address for browsers (WebSocket, path /ws), e.g. :7001 (default: $GATEWAY_WS_LISTEN). Empty: TCP only")
		wsOrigin = flag.String("ws-origins", os.Getenv("GATEWAY_WS_ORIGINS"), "comma-separated page origins allowed to connect, e.g. https://game.example.com; * allows any (default: $GATEWAY_WS_ORIGINS). Empty: only pages from the gateway's own host")
		wsCert   = flag.String("ws-cert", os.Getenv("GATEWAY_WS_CERT"), "TLS certificate file for the WebSocket listener (wss); leave empty behind a TLS-terminating load balancer")
		wsKey    = flag.String("ws-key", os.Getenv("GATEWAY_WS_KEY"), "TLS key file for the WebSocket listener")
		lobby    = flag.String("lobby", "127.0.0.1:9100", "lobby server address")
		redisAdr = flag.String("redis", os.Getenv("REDIS_ADDR"), "Redis address host:port (default: $REDIS_ADDR); the gateway finds game servers there. Empty: no game server can be found")
		redisPw  = flag.String("redis-password", os.Getenv("REDIS_PASSWORD"), "Redis password (default: $REDIS_PASSWORD)")
		redisDB  = flag.Int("redis-db", envInt("REDIS_DB"), "Redis database number (default: $REDIS_DB)")
		secret   = flag.String("secret", os.Getenv("GATEWAY_SECRET"), "HMAC secret for signed tokens (default: $GATEWAY_SECRET)")
		iamURL   = flag.String("iam-url", os.Getenv("IAM_URL"), "IAM server address, e.g. http://iam:8080 (default: $IAM_URL). Players then log in with their IAM access token")
		iamSvc   = flag.String("iam-service", envOr("IAM_SERVICE", "GAME"), "service code of the game in IAM (default: $IAM_SERVICE or GAME)")
		iamUsage = flag.Int64("iam-usage-seconds", 180, "seconds of the service that entering a game charges to the player's plan; 0 charges nothing")
		dsn      = flag.String("dsn", os.Getenv("GAME_DSN"), "MySQL DSN of the game database (default: $GAME_DSN); holds the IAM account <-> player ID table. Empty: kept in memory (local use only)")
		dev      = flag.Bool("dev", false, "INSECURE: treat LoginReq.token as the player ID instead of verifying it")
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

	var (
		auth   gateway.Authenticator
		iamCfg *gateway.IAM
	)
	switch {
	case *dev:
		log.Warn("dev auth enabled: any client can claim any player ID")
		auth = gateway.DevAuth{}
	case *iamURL != "":
		var users store.Users
		if *dsn != "" {
			db, err := store.OpenMySQL(ctx, *dsn)
			if err != nil {
				log.Error("cannot open MySQL", "err", err)
				os.Exit(1)
			}
			defer db.Close()
			users = db
		} else {
			log.Warn("no -dsn / $GAME_DSN: IAM accounts get player IDs from memory, which restart from 1 on every start; local use only")
			users = store.NewMemoryUsers()
		}
		iamCfg = &gateway.IAM{
			Client:       &iam.Client{BaseURL: strings.TrimRight(*iamURL, "/")},
			Users:        users,
			Service:      *iamSvc,
			UsageSeconds: *iamUsage,
		}
		log.Info("auth: IAM", "url", *iamURL, "service", *iamSvc, "usageSeconds", *iamUsage)
	case *secret != "":
		auth = gateway.HMACAuth{Secret: []byte(*secret)}
	default:
		log.Error("no authentication configured: set -iam-url (or $IAM_URL), -secret (or $GATEWAY_SECRET), or pass -dev for local development")
		os.Exit(2)
	}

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
		WSAddr:     *wsAddr,
		WSOrigins:  splitList(*wsOrigin),
		WSCertFile: *wsCert,
		WSKeyFile:  *wsKey,
		LobbyAddr:  *lobby,
		Auth:       auth,
		IAM:        iamCfg,
		Registry:   reg,
		Logger:     log,
	})
	if err := srv.Listen(); err != nil {
		log.Error("listen failed", "err", err)
		os.Exit(1)
	}

	if err := srv.ListenWS(); err != nil {
		log.Error("websocket listen failed", "err", err)
		os.Exit(1)
	}
	if *wsAddr != "" && *wsOrigin == "*" {
		log.Warn("websocket origins: * lets pages from any site connect")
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

// envOr returns the environment variable, or def when it is unset or empty.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// splitList splits a comma-separated list, dropping blanks.
func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
