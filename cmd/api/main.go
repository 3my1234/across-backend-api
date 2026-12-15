package main

import (
	"context"
	"log"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"across/backend/internal/buildinfo"
	"across/backend/internal/config"
	"across/backend/internal/db"
	appmiddleware "across/backend/internal/middleware"
	"across/backend/internal/migrations"
	"across/backend/internal/routes"
	"across/backend/internal/traffic"
	"across/backend/internal/workers"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/compress"
	"github.com/gofiber/fiber/v2/middleware/cors"
	"github.com/gofiber/fiber/v2/middleware/logger"
	"github.com/gofiber/fiber/v2/middleware/recover"
	"github.com/gofiber/fiber/v2/middleware/requestid"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cfg := config.Load()
	if err := cfg.Validate("api"); err != nil {
		log.Fatal(err)
	}
	log.Printf("build_identity %v", buildinfo.Snapshot("api"))
	store, err := db.New(ctx, cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer store.Close()

	if cfg.RunMigrations {
		if err := migrations.Run(ctx, store.PG); err != nil {
			log.Fatal(err)
		}
	}
	if cfg.AppEnv == "production" || cfg.AppEnv == "staging" {
		checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := db.VerifyProviderRenewalSchema(checkCtx, store.PG)
		if err == nil {
			err = db.VerifyJobsSchema(checkCtx, store.PG)
		}
		if err == nil {
			err = db.VerifyReferralCodeSchema(checkCtx, store.PG)
		}
		cancel()
		if err != nil {
			log.Fatal(err)
		}
	}
	app := fiber.New(fiber.Config{
		AppName:      "Across API",
		ServerHeader: "Across",
		ReadTimeout:  60 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  30 * time.Second,
	})
	admission := appmiddleware.NewAdmission(cfg.HTTPMaxInFlight)
	metrics := appmiddleware.NewRequestMetrics()
	app.Use(metrics.Handler)
	app.Use(requestid.New())
	app.Use(recover.New())
	app.Use(appmiddleware.TrustedClientIP(cfg.TrustedProxyCIDRs))
	// CORS must also apply to early overload/draining rejections so browser
	// clients can distinguish a retryable 503 from a network failure.
	app.Use(cors.New(cors.Config{
		AllowOrigins:  cfg.AllowedOrigins,
		AllowHeaders:  "Origin, Content-Type, Accept, Authorization, X-Admin-Token, X-Client-Country-Code, Cache-Control, If-None-Match",
		ExposeHeaders: "ETag, Retry-After",
		AllowMethods:  "GET,POST,PUT,PATCH,DELETE,OPTIONS",
	}))
	app.Use(traffic.CountRequests)
	app.Use(admission.Handler)
	app.Use(appmiddleware.DistributedRateLimit(store.Redis, "api", cfg.RateLimitPerMinute, time.Minute))
	app.Use(appmiddleware.CatalogFreshness(store.PG))
	app.Use(appmiddleware.SharedPublicCache(store.Redis, time.Duration(cfg.PublicCacheTTLSeconds)*time.Second))
	app.Use(compress.New(compress.Config{Level: compress.LevelBestSpeed}))
	app.Use(logger.New(logger.Config{
		Format: "${time} ${status} ${latency} ${method} ${path} request_id=${locals:requestid} error=${error}\n",
	}))
	realtimeSnapshot := routes.Register(app, store.PG, store.ReadPG, store.Redis, cfg, metrics.Snapshot)

	go traffic.Run(ctx, store.PG, store.Redis)

	// Backward-compatible single-resource mode. At scale, set this false and
	// run one or more /app/across-worker services independently.
	if cfg.RunInlineWorkers {
		go workers.Run(ctx, store.PG, cfg, store.Redis)
	}

	log.Printf("service configuration: privy_app_id_set=%t privy_app_secret_set=%t s3_region_set=%t s3_bucket_set=%t smtp_set=%t ses_feedback_set=%t",
		strings.TrimSpace(cfg.PrivyAppID) != "", strings.TrimSpace(cfg.PrivyAppSecret) != "",
		strings.TrimSpace(cfg.AWSRegion) != "", strings.TrimSpace(cfg.S3BucketName) != "",
		strings.TrimSpace(cfg.SMTPHost) != "" && strings.TrimSpace(cfg.SMTPUsername) != "" && strings.TrimSpace(cfg.SMTPPassword) != "",
		strings.TrimSpace(cfg.SESSNSTopicARN) != "")
	serverErrors := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := metrics.ExportRuntime(store.PG, realtimeSnapshot); err != nil {
					log.Print("runtime metrics export unavailable")
				}
				pool := store.PG.Stat()
				log.Printf("api_capacity admission=%v db_acquired=%d db_max=%d db_wait_ms=%d db_cancelled=%d", admission.Snapshot(), pool.AcquiredConns(), pool.MaxConns(), pool.AcquireDuration().Milliseconds(), pool.CanceledAcquireCount())
			}
		}
	}()
	go func() { serverErrors <- app.Listen(cfg.HTTPAddr) }()
	select {
	case err := <-serverErrors:
		if err != nil {
			log.Fatal(err)
		}
	case <-ctx.Done():
		admission.Drain()
		// Give a readiness-based balancer time to stop routing new traffic.
		time.Sleep(3 * time.Second)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
		defer cancel()
		if err := app.ShutdownWithContext(shutdownCtx); err != nil {
			log.Printf("graceful shutdown error: %v", err)
		}
	}
}
