// Command server runs SyncStream: the WebSocket server, the HTTP API and the web page.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	_ "net/http/pprof" // registers /debug/pprof/ on http.DefaultServeMux, served only on SYNCSTREAM_DEBUG_ADDR
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Munna-Git/syncstream/internal/accounts"
	"github.com/Munna-Git/syncstream/internal/auth"
	"github.com/Munna-Git/syncstream/internal/config"
	"github.com/Munna-Git/syncstream/internal/gateway"
	"github.com/Munna-Git/syncstream/internal/realtime"
	"github.com/Munna-Git/syncstream/internal/store"
	"github.com/Munna-Git/syncstream/web"
)

// storage is what main needs from either store implementation.
type storage interface {
	realtime.Store
	accounts.Store
	gateway.Pinger
	Close() error
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	// ctx is cancelled on Ctrl+C or SIGTERM (what Docker, Fly.io and
	// Kubernetes send before stopping a container).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var st storage
	if cfg.DatabaseURL == "" {
		log.Warn("SYNCSTREAM_DATABASE_URL not set: using in-memory storage, data is lost on restart")
		st = store.NewMemory()
	} else {
		pg, err := store.OpenPostgres(ctx, cfg.DatabaseURL)
		if err != nil {
			return err
		}
		st = pg
	}
	defer st.Close()

	rtCfg := realtime.Config{
		MaxRoomMembers: cfg.MaxRoomMembers,
		SendBuffer:     cfg.SendBuffer,
		IdleTimeout:    cfg.RoomIdleTimeout,
		InstanceID:     cfg.InstanceID, // empty: realtime picks hostname plus a random suffix
	}
	hub := realtime.NewHub(rtCfg, st, log)
	issuer := auth.NewIssuer(cfg.TokenSecret, cfg.TokenTTL)
	gw := gateway.New(gateway.Options{
		Accounts:       accounts.NewService(st, accounts.DefaultIterations),
		AllowGuests:    cfg.AllowGuests,
		TrustProxy:     cfg.TrustProxy,
		APIKey:         cfg.APIKey,
		AllowedOrigins: cfg.AllowedOrigins,
		MaxConnections: cfg.MaxConnections,
		Realtime:       rtCfg,
		WebFiles:       web.Files(),
	}, hub, issuer, st, log)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           gw.Handler(),
		ReadHeaderTimeout: 5 * time.Second, // protects against clients that send headers very slowly
		IdleTimeout:       60 * time.Second,
	}

	if cfg.DebugAddr != "" {
		// Profiling runs on its own address, never on the public one: it
		// reveals internals and can be expensive. Bind it to localhost and
		// reach it through an SSH tunnel on a real server.
		go func() {
			log.Info("profiling enabled", "addr", cfg.DebugAddr)
			if err := http.ListenAndServe(cfg.DebugAddr, nil); err != nil {
				log.Error("profiling server", "err", err)
			}
		}()
	}

	serveErr := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.Addr, "dev", cfg.DevMode, "instance", hub.InstanceID())
		serveErr <- srv.ListenAndServe()
	}()
	gw.SetReady(true)

	select {
	case err := <-serveErr:
		return err // could not listen, for example the port is taken
	case <-ctx.Done():
	}

	// Graceful shutdown, in this order:
	//  1. Report not ready, so a load balancer stops sending new users.
	//  2. Close every room: tell clients to reconnect, save state, disconnect.
	//     http.Server.Shutdown alone would not do this: it does not track
	//     WebSocket connections, because they were "hijacked" from it.
	//  3. Stop the HTTP server and wait for in-flight requests.
	log.Info("shutting down")
	gw.SetReady(false)
	sctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := hub.Shutdown(sctx); err != nil {
		log.Error("rooms did not all close in time", "err", err)
	}
	if err := srv.Shutdown(sctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("http shutdown", "err", err)
	}
	log.Info("stopped cleanly")
	return nil
}
