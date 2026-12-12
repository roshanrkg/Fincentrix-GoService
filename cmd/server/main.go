package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"fincentrix-ledger/internal/api"
	"fincentrix-ledger/internal/config"
	"fincentrix-ledger/internal/db"
	"fincentrix-ledger/internal/emi"
	"fincentrix-ledger/internal/events"
	"fincentrix-ledger/internal/ledger"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("[startup] config load failed: %v", err)
	}

	mysqlConn, err := db.Connect(cfg.MySQLDSN())
	if err != nil {
		log.Fatalf("[startup] mysql connect failed: %v", err)
	}
	defer mysqlConn.Close()
	log.Println("[startup] MySQL connected successfully")

	migCtx, migCancel := context.WithTimeout(context.Background(), 15*time.Second)
	if err := db.RunMigrations(migCtx, mysqlConn); err != nil {
		migCancel()
		log.Fatalf("[startup] migrations failed: %v", err)
	}
	migCancel()
	log.Println("[startup] Ledger & EMI schema migrations verified")

	publisher := events.NewPublisher(cfg.RedisAddr, cfg.RedisStreamKey)
	defer publisher.Close()
	if err := publisher.Ping(context.Background()); err != nil {
		log.Printf("[startup] warning: Redis not reachable at %s (%v) — events will retry on publish", cfg.RedisAddr, err)
	} else {
		log.Printf("[startup] Redis connected at %s (stream: %s)", cfg.RedisAddr, cfg.RedisStreamKey)
	}

	ledgerSvc := ledger.NewService(mysqlConn)
	emiSvc := emi.NewService(mysqlConn, ledgerSvc, publisher, cfg.LateFeeFlat)
	handler := api.NewHandler(mysqlConn, emiSvc, ledgerSvc, publisher)

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux, cfg.InternalServiceKey)

	server := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      api.LoggingMiddleware(mux),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Background goroutine: periodic overdue EMI sweeper
	workerCtx, workerCancel := context.WithCancel(context.Background())
	defer workerCancel()

	go func() {
		ticker := time.NewTicker(cfg.OverdueSweepEvery)
		defer ticker.Stop()
		log.Printf("[sweeper] overdue EMI worker started (interval: %s)", cfg.OverdueSweepEvery)

		for {
			select {
			case <-workerCtx.Done():
				log.Println("[sweeper] overdue EMI worker stopped")
				return
			case <-ticker.C:
				sweepCtx, cancel := context.WithTimeout(workerCtx, 30*time.Second)
				marked, err := emiSvc.SweepOverdueEMIs(sweepCtx)
				cancel()
				if err != nil {
					log.Printf("[sweeper] error: %v", err)
				} else if marked > 0 {
					log.Printf("[sweeper] marked %d installment(s) OVERDUE", marked)
				}
			}
		}
	}()

	// Start HTTP server
	go func() {
		log.Printf("[startup] Fincentrix Ledger & EMI Engine listening on :%s", cfg.Port)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("[server] fatal listen error: %v", err)
		}
	}()

	// Graceful shutdown on SIGINT / SIGTERM
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	sig := <-quit
	log.Printf("[shutdown] received signal %s, shutting down gracefully...", sig)

	workerCancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("[shutdown] forced shutdown: %v", err)
	}
	log.Println("[shutdown] fincentrix-ledger stopped cleanly")
}
