// SPDX-License-Identifier: GPL-2.0-only
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	configPath := flag.String("config", "smn-imp.toml", "path to the TOML configuration file")
	flag.Parse()

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	cache := NewCache(cfg.Cache.TTL, cfg.Cache.Revalidate, cfg.Cache.StaleTTL, cfg.Cache.MaxEntries)
	smn := NewSMN(cfg.SMN)
	geo := NewGeo(cfg.Geo)
	svc := NewService(smn, geo, cache, cfg.SMN.DefaultCity)

	handler, err := NewServer(cfg, svc)
	if err != nil {
		log.Fatalf("server: %v", err)
	}

	srv := &http.Server{
		Addr:              cfg.Server.Addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       cfg.Server.ReadTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout,
		IdleTimeout:       cfg.Server.IdleTimeout,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go cache.janitor(ctx)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	log.Printf("startup: listening on %s cache_ttl=%s revalidate=%s stale=%s raw=%v routes=%v hosts=%v",
		cfg.Server.Addr, cfg.Cache.TTL, cfg.Cache.Revalidate, cfg.Cache.StaleTTL, cfg.API.Raw, cfg.UI.Routes, cfg.UI.Hosts)

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	case <-ctx.Done():
		log.Printf("shutdown: draining connections")
		shCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shCtx); err != nil {
			log.Printf("shutdown: %v", err)
		}
		<-errCh
	}
}
