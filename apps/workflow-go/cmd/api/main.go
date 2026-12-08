package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	backend "github.com/dataflow-poc/workflow-go/internal/api"
	"github.com/dataflow-poc/workflow-go/internal/config"
	"github.com/dataflow-poc/workflow-go/internal/migrate"
	"github.com/jackc/pgx/v5"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	cfg := config.Load()
	warnings, err := cfg.ValidateAPI()
	if err != nil {
		slog.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	for _, warning := range warnings {
		slog.Warn("insecure development configuration", "problem", warning)
	}
	if err := migrateSchema(ctx, cfg); err != nil {
		slog.Error("database schema", "error", err)
		os.Exit(1)
	}
	server, err := backend.New(ctx, cfg)
	if err != nil {
		slog.Error("initialize API", "error", err)
		os.Exit(1)
	}
	defer server.Close()
	server.StartBackground(ctx)
	httpServer := &http.Server{Addr: net.JoinHostPort(os.Getenv("API_HOST"), server.Config.APIPort), Handler: server.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()
	slog.Info("API started", "port", server.Config.APIPort)
	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("API stopped", "error", err)
		os.Exit(1)
	}
}

// migrateSchema applies the missing db/NNN_*.sql files through DATABASE_URL
// (the schema owner), so `helm upgrade` and `docker compose up` reach an
// existing database. With MIGRATE_ON_START=false it only checks: production
// refuses to start on an out-of-date schema, development logs a warning.
func migrateSchema(ctx context.Context, cfg config.Config) error {
	migrations, err := migrate.Load(cfg.MigrationsDir)
	if errors.Is(err, fs.ErrNotExist) && !cfg.Production {
		slog.Warn("schema migrations not checked: MIGRATIONS_DIR does not exist", "dir", cfg.MigrationsDir)
		return nil
	}
	if err != nil {
		return fmt.Errorf("load migrations from MIGRATIONS_DIR: %w", err)
	}
	conn, err := pgx.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect with DATABASE_URL: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if cfg.MigrateOnStart {
		applied, err := migrate.Apply(ctx, conn, migrations)
		if err != nil {
			return err
		}
		slog.Info("database schema is up to date", "applied", len(applied), "known", len(migrations))
		return nil
	}
	pending, err := migrate.Pending(ctx, conn, migrations)
	if err != nil || len(pending) == 0 {
		return err
	}
	problem := fmt.Sprintf("database schema is missing migrations %v; run them or unset MIGRATE_ON_START=false", pending)
	if cfg.Production {
		return fmt.Errorf("refusing to start in production: %s", problem)
	}
	slog.Warn("database schema is out of date", "problem", problem)
	return nil
}
