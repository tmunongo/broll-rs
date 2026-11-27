package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"broll-rs/pkg/config"
	"broll-rs/pkg/db"
	"broll-rs/pkg/routes"
	"broll-rs/pkg/services"
)

type customTransport struct {
	transport http.RoundTripper
}

func (c *customTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("User-Agent", "broll-harness/1.0")
	return c.transport.RoundTrip(req)
}

func main() {
	cfg := config.FromEnv()
	if cfg.AccessPassword == "" && cfg.BindHost != "localhost" && !net.ParseIP(cfg.BindHost).IsLoopback() {
		log.Fatal("ACCESS_PASSWORD is required for a non-loopback BIND_HOST")
	}
	log.Printf("Downloads dir: %s", cfg.DownloadsDir)

	if err := os.MkdirAll(cfg.DownloadsDir, 0755); err != nil {
		log.Fatalf("Failed to create downloads directory: %v", err)
	}

	gormDB, err := db.InitDB(cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}
	log.Printf("Database ready: %s", cfg.DatabaseURL)

	httpClient := &http.Client{
		Timeout: 10 * time.Minute,
		Transport: &customTransport{
			transport: http.DefaultTransport,
		},
	}

	app := &routes.App{
		DB:     gormDB,
		Config: cfg,
		HTTP:   httpClient,
	}

	router := routes.NewRouter(app)

	addr := net.JoinHostPort(cfg.BindHost, strconv.Itoa(cfg.Port))
	log.Printf("Listening on http://%s", addr)

	server := &http.Server{Addr: addr, Handler: router, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		services.RunDownloads(ctx, gormDB, cfg)
	}()
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("HTTP server failed: %v", err)
	}
	<-shutdownDone
	<-workerDone
}
