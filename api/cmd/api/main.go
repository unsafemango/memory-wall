package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	// Timezone data, since the API image doesn't ship the system's.
	_ "time/tzdata"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/unsafemango/memory-wall/internal/ai"
	"github.com/unsafemango/memory-wall/internal/auth"
	"github.com/unsafemango/memory-wall/internal/email"
	httpapi "github.com/unsafemango/memory-wall/internal/http"
	"github.com/unsafemango/memory-wall/internal/jobs"
	"github.com/unsafemango/memory-wall/internal/live"
	"github.com/unsafemango/memory-wall/internal/storage"
	"github.com/unsafemango/memory-wall/internal/store"
)

func main() {
	// ctx is cancelled on Ctrl-C or when Docker stops the container.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// One JSON object per log line, so logs can be searched by field.
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		fatal("DATABASE_URL is not set")
	}

	siteURL := os.Getenv("SITE_URL")
	if siteURL == "" {
		siteURL = "http://localhost:3000"
	}

	poolConfig, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		fatal("DATABASE_URL", "error", err)
	}
	// Close connections soon after they go quiet. Neon only lets a database
	// sleep, and stop counting compute time, once nothing is connected.
	poolConfig.MaxConnIdleTime = time.Minute
	poolConfig.HealthCheckPeriod = 30 * time.Second
	db, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		fatal("connect to database", "error", err)
	}
	defer db.Close()

	if err := db.Ping(ctx); err != nil {
		fatal("ping database", "error", err)
	}

	var aiClient *ai.Client
	if key := os.Getenv("ANTHROPIC_API_KEY"); key != "" {
		aiClient = ai.NewClient(key)
	} else {
		logger.Warn("ANTHROPIC_API_KEY is not set, the writing helper is turned off")
	}

	var linkSealer *auth.Sealer
	if key := os.Getenv("INVITATION_LINK_KEY"); key != "" {
		if linkSealer, err = auth.NewSealer(key); err != nil {
			fatal("INVITATION_LINK_KEY", "error", err)
		}
	} else {
		logger.Warn("INVITATION_LINK_KEY is not set, personal invite links can only be copied when they're made")
	}

	mailer := email.New(os.Getenv("RESEND_API_KEY"), os.Getenv("EMAIL_FROM"), os.Getenv("RESEND_BASE_URL"))
	if !mailer.Enabled() {
		logger.Warn("RESEND_API_KEY or EMAIL_FROM is not set, email is turned off")
	}

	files := storage.New(storage.Config{
		Endpoint:       os.Getenv("S3_ENDPOINT"),
		PublicEndpoint: os.Getenv("S3_PUBLIC_ENDPOINT"),
		Region:         os.Getenv("S3_REGION"),
		AccessKey:      os.Getenv("S3_ACCESS_KEY"),
		SecretKey:      os.Getenv("S3_SECRET_KEY"),
		Bucket:         os.Getenv("S3_BUCKET"),
	})

	// Database change notifications, passed on to open pages as they happen.
	hub := live.NewHub()
	go live.Listen(ctx, db, hub, logger)

	// The job worker runs alongside the HTTP server for the life of the program.
	worker := jobs.NewWorker(jobs.NewStore(db), logger)
	worker.Handle(store.JobProcessVideo, jobs.NewVideoProcessor(files, store.NewMediaStore(db)).Handle)
	worker.Handle(store.JobNotifyMemories, jobs.NewMemoryNotifier(mailer, store.NewSubmissionStore(db), siteURL).Handle)
	server := httpapi.NewServer(httpapi.Deps{
		Organizers:  store.NewOrganizerStore(db),
		Sessions:    store.NewSessionStore(db),
		Events:      store.NewEventStore(db),
		Invitations: store.NewInvitationStore(db),
		Submissions: store.NewSubmissionStore(db),
		AI:          aiClient,
		Storage:     files,
		SiteURL:     siteURL,
		TrustProxy:  os.Getenv("TRUST_PROXY_HEADERS") == "true",
		Logger:      logger,
		LinkSealer:  linkSealer,
		Hub:         hub,
		Mailer:      mailer,
		JobsQueued:  worker.Wake,
	})

	workerDone := make(chan struct{})
	go func() {
		worker.Run(ctx)
		close(workerDone)
	}()

	srv := &http.Server{Addr: ":8080", Handler: server.Routes()}
	srv.RegisterOnShutdown(server.StopStreams)
	go func() {
		logger.Info("listening", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fatal("http server", "error", err)
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown", "error", err)
	}
	<-workerDone
}

func fatal(msg string, args ...any) {
	slog.Error(msg, args...)
	os.Exit(1)
}
