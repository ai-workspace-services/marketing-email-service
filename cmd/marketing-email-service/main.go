package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/ai-workspace-services/marketing-email-service/internal/auth"
	"github.com/ai-workspace-services/marketing-email-service/internal/marketing"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	if os.Getenv("GIN_MODE") == "" {
		gin.SetMode(gin.ReleaseMode)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := openDatabase()
	if err != nil {
		logger.Error("failed to initialize database", "err", err)
		os.Exit(1)
	}

	store := marketing.NewStore(db)
	schemaManaged := parseBool(os.Getenv("MARKETING_EMAIL_SCHEMA_MANAGED"))
	if !schemaManaged {
		if err := store.AutoMigrate(); err != nil {
			logger.Error("failed to migrate marketing email schema", "err", err)
			os.Exit(1)
		}
	}

	// Ensure default onboarding rows exist once at startup (queries first, inserts only missing).
	initCtx, initCancel := context.WithTimeout(ctx, 10*time.Second)
	if _, err := store.ListOnboardingSteps(initCtx); err != nil {
		logger.Warn("onboarding step initialization check failed", "err", err)
	}
	initCancel()

	var userReader auth.UserReader
	var directory marketing.AccountDirectory
	if db.Migrator().HasTable("users") {
		userReader = auth.NewGORMUserReader(db)
		directory = marketing.NewGORMAccountDirectory(db)
	}

	verifierCfg := auth.VerifierConfigFromEnv(userReader)
	verifier := auth.NewVerifier(verifierCfg)

	smtpCfg := marketing.SMTPConfigFromEnv()
	var (
		sender           marketing.Sender = marketing.NoopSender
		senderConfigured bool
	)
	if smtpCfg.Host != "" && smtpCfg.From != "" {
		smtpSender, smtpErr := marketing.NewSMTPSender(smtpCfg)
		if smtpErr != nil {
			logger.Error("invalid SMTP configuration", "err", smtpErr)
			os.Exit(1)
		}
		sender = smtpSender
		senderConfigured = true
	}

	workerEnabled := true
	if raw := strings.TrimSpace(os.Getenv("MARKETING_EMAIL_WORKER_ENABLED")); raw != "" {
		workerEnabled = parseBool(raw)
	}
	pollInterval := marketing.PollIntervalFromEnv()
	svc := marketing.NewService(store, directory, marketing.ServiceConfig{
		Sender:           sender,
		SenderConfigured: senderConfigured,
		PollInterval:     pollInterval,
		WorkerEnabled:    workerEnabled,
		Version:          strings.TrimSpace(os.Getenv("APP_VERSION")),
	})
	svc.StartWorker(ctx)

	router := marketing.NewRouter(marketing.Server{
		Service:  svc,
		Verifier: verifier,
	})

	addr := strings.TrimSpace(os.Getenv("LISTEN_ADDR"))
	if addr == "" {
		port := strings.TrimSpace(os.Getenv("PORT"))
		if port == "" {
			port = "8080"
		}
		addr = ":" + port
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Info("marketing-email-service listening",
			"addr", addr,
			"schema_managed", schemaManaged,
			"sender_ready", senderConfigured,
			"worker_enabled", workerEnabled,
			"poll_interval", pollInterval.String(),
		)
		if serveErr := srv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			logger.Error("http server error", "err", serveErr)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down marketing-email-service")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("graceful shutdown timed out", "err", err)
	}
}

func openDatabase() (*gorm.DB, error) {
	if dsn := strings.TrimSpace(os.Getenv("DATABASE_URL")); dsn != "" {
		if strings.HasPrefix(dsn, "sqlite://") || strings.HasPrefix(dsn, "file:") || strings.HasSuffix(dsn, ".db") {
			return gorm.Open(sqlite.Open(strings.TrimPrefix(dsn, "sqlite://")), &gorm.Config{})
		}
		return gorm.Open(postgres.Open(dsn), &gorm.Config{})
	}
	host := strings.TrimSpace(os.Getenv("DB_HOST"))
	if host == "" {
		return gorm.Open(sqlite.Open("file:marketing_email_service.db?cache=shared"), &gorm.Config{})
	}
	port := strings.TrimSpace(os.Getenv("DB_PORT"))
	if port == "" {
		port = "5432"
	}
	user := firstNonEmpty(os.Getenv("POSTGRES_USER"), os.Getenv("DB_USER"), "postgres")
	pass := firstNonEmpty(os.Getenv("POSTGRES_PASSWORD"), os.Getenv("DB_PASSWORD"))
	name := firstNonEmpty(os.Getenv("DB_NAME"), "account")
	sslMode := firstNonEmpty(os.Getenv("DB_SSLMODE"), "disable")
	pgURL := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(user, pass),
		Host:   fmt.Sprintf("%s:%s", host, port),
		Path:   name,
	}
	q := pgURL.Query()
	q.Set("sslmode", sslMode)
	pgURL.RawQuery = q.Encode()
	return gorm.Open(postgres.Open(pgURL.String()), &gorm.Config{})
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func parseBool(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
