package routes

import (
	"context"
	"strings"
	"time"

	"across/backend/internal/branding"
	"across/backend/internal/buildinfo"
	"across/backend/internal/config"
	"across/backend/internal/controllers"
	"across/backend/internal/middleware"
	"across/backend/internal/providerlinks"
	"across/backend/internal/realtime"

	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func Register(app *fiber.App, db, readDB *pgxpool.Pool, cache *redis.Client, cfg config.Config, runtimeSnapshots ...func() map[string]any) func() map[string]any {
	payments := controllers.NewPaymentController(db, cfg)
	playBilling := controllers.NewPlayBillingController(db)
	admin := controllers.NewAdminController(db, cfg)
	orders := controllers.NewOrderController(db, cfg.FlutterwaveCustomerPaysFees, func() bool { return cfg.ProviderSubscriptionsRequired(time.Now().UTC()) })
	if readDB == nil {
		readDB = db
	}
	// Read operational prices from the database that commits seller edits.
	// Revision-keyed Redis still shares catalogue responses across buyers.
	catalog := controllers.NewCatalogController(db, cfg)
	discovery := controllers.NewDiscoveryController(db, cfg)
	uploads := controllers.NewUploadController(cfg)
	reviews := controllers.NewReviewController(db)
	notifications := controllers.NewNotificationsController(db)
	webPush := controllers.NewWebPushController(db, cfg)
	ops := controllers.NewOpsController(db)
	dev := controllers.NewDevController(db, cfg)
	authController := controllers.NewAuthController(db, cfg)
	sesController := controllers.NewSESController(db, cfg)
	xpController := controllers.NewXPController(db)
	referralController := controllers.NewReferralController(db)
	waitlist := controllers.NewWaitlistController(db)
	supportController := controllers.NewSupportController(db)
	messageReceipts := controllers.NewMessageReceiptsController(db)
	analyticsController := controllers.NewAnalyticsController(db)
	profileController := controllers.NewProfileController(db)
	marketplaceController := controllers.NewProviderMarketplaceController(db, cfg)
	communityController := controllers.NewCommunityController(db, cfg, cache)
	safetyController := controllers.NewSafetyController(db, cfg)
	assistantController := controllers.NewAssistantController(cfg)
	// Experimental limits, not a capacity claim. The Redis switch defaults off.
	realtimeHub := realtime.NewHub(256, 3)
	realtimeBridge := realtime.NewRedisBridge(cache, realtimeHub)
	realtimeRelay := &realtime.PostgresRelay{DB: db, Redis: cache}
	realtimeContext, stopRealtime := context.WithCancel(context.Background())
	if cache != nil {
		go realtimeBridge.Run(realtimeContext)
		go realtimeRelay.Run(realtimeContext)
	}
	app.Hooks().OnShutdown(func() error { stopRealtime(); return nil })
	realtimeSockets := &realtime.SocketServer{Hub: realtimeHub, Bridge: realtimeBridge, Redis: cache, SourceReady: realtimeRelay.Ready}
	realtimeSnapshot := func() map[string]any {
		snapshot := realtimeHub.Snapshot()
		snapshot["redis_ready"] = realtimeBridge.Ready()
		snapshot["database_relay_ready"] = realtimeRelay.Ready()
		snapshot["database_relay_forward_failures_total"] = realtimeRelay.ForwardFailures()
		return snapshot
	}
	privateCommunity := func(c *fiber.Ctx) error { c.Set("Cache-Control", "private, no-store"); return c.Next() }
	authRateLimit := middleware.DistributedRateLimit(cache, "auth", 20, time.Minute)
	// Password hashing is CPU-bound. An independent, non-queuing bulkhead
	// keeps a login/signup spike from occupying every application request slot.
	// Rejections retain the existing JSON/Retry-After contract; no work is replayed.
	passwordAdmission := middleware.NewBoundedPasswordAdmission(2, 30, 4*time.Second)
	adminPasswordAdmission := middleware.NewBoundedPasswordAdmission(1, 4, 4*time.Second)
	playAdmission := middleware.NewAdmission(2)
	playRateLimit := middleware.DistributedUserRateLimit(cache, "play-billing", 30, time.Minute)

	app.Get("/", func(c *fiber.Ctx) error { return c.SendString("OK") })

	app.Get("/open/provider", providerlinks.Landing)

	v1 := app.Group("/api/v1")
	v1.Post("/webhooks/google-play", playAdmission.Handler, playBilling.Notification)
	// Friend invitations and connection advertising are retired from launch.
	v1.Use(func(c *fiber.Ctx) error {
		err := c.Next()
		if c.GetRespHeader("Cache-Control") != "" {
			return err
		}
		path := c.Path()
		if c.Method() == fiber.MethodGet &&
			(path == "/api/v1/products" ||
				strings.HasPrefix(path, "/api/v1/products/") &&
					!strings.Contains(path, "/reviews") && !strings.Contains(path, "/mine")) {
			// Product prices and inventory are operational data. Keep a very short
			// shared cache window; explicit app refreshes use a cache-busting query.
			c.Set(fiber.HeaderCacheControl, "public, max-age=5, stale-while-revalidate=10")
			c.Vary(fiber.HeaderAcceptEncoding)
			return err
		}
		c.Set(fiber.HeaderCacheControl, "private, no-store")
		return err
	})
	v1.Post("/waitlist", middleware.DistributedRateLimit(cache, "waitlist", 20, time.Hour), waitlist.Join)
	v1.Get("/health", func(c *fiber.Ctx) error {
		return c.JSON(fiber.Map{"ok": true})
	})
	v1.Get("/ready", func(c *fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(c.Context(), 2*time.Second)
		defer cancel()
		databaseReady := db.Ping(ctx) == nil
		readDatabaseReady := readDB == db && databaseReady
		if readDB != db {
			readDatabaseReady = readDB.Ping(ctx) == nil
		}
		communitySchemaReady := databaseReady && controllers.CommunitySchemaReady(ctx, db)
		providerNotificationsReady := databaseReady && controllers.ProviderNativeNotificationsReady(ctx, db)
		redisReady := cache != nil
		if redisReady {
			redisReady = cache.Ping(ctx).Err() == nil
		} else if cfg.RedisOptional {
			redisReady = true
		}
		// Readiness must never depend on a live call to an external identity
		// provider; that would eject every healthy replica during a Privy outage.
		privyReady := strings.TrimSpace(cfg.PrivyAppID) != "" && strings.TrimSpace(cfg.PrivyAppSecret) != ""
		storageReady := strings.TrimSpace(cfg.AWSRegion) != "" && strings.TrimSpace(cfg.S3BucketName) != "" && strings.TrimSpace(cfg.AWSAccessKeyID) != "" && strings.TrimSpace(cfg.AWSSecretAccessKey) != ""
		emailReady := strings.TrimSpace(cfg.SMTPHost) != "" && strings.TrimSpace(cfg.SMTPUsername) != "" && strings.TrimSpace(cfg.SMTPPassword) != "" && strings.TrimSpace(cfg.SMTPFromEmail) != ""
		ready := databaseReady && readDatabaseReady && redisReady && communitySchemaReady && providerNotificationsReady
		pool := db.Stat()
		status := fiber.StatusOK
		if !ready {
			status = fiber.StatusServiceUnavailable
		}
		return c.Status(status).JSON(fiber.Map{
			"ok": ready,
			"checks": fiber.Map{
				"provider_notifications": providerNotificationsReady,
				"database":               databaseReady,
				"community_schema":       communitySchemaReady,
				"read_database":          readDatabaseReady,
				"redis":                  redisReady,
				"email_delivery":         emailReady,
				"google_auth":            privyReady,
				"profile_uploads":        storageReady,
			},
			"database_pool": fiber.Map{
				"acquired": pool.AcquiredConns(),
				"idle":     pool.IdleConns(),
				"max":      pool.MaxConns(),
			},
		})
	})
	v1.Get("/products", catalog.ListProducts)
	v1.Get("/catalog/version", middleware.CatalogVersion(db))
	v1.Get("/buyer-markets", orders.ListBuyerMarkets)
	v1.Get("/products/flash-sale", catalog.ListFlashSales)
	v1.Get("/public/brand/logo.png", func(c *fiber.Ctx) error {
		// The versioned email URL allows a logo refresh while keeping normal CDN
		// caching. Avoid immutable here because email image proxies cache hard.
		c.Set(fiber.HeaderCacheControl, "public, max-age=3600")
		c.Type("png")
		return c.Send(branding.Logo)
	})
	v1.Get("/products/:product_id/recommendations", catalog.ListRecommendations)
	v1.Get("/discovery", middleware.DistributedRateLimit(cache, "discovery", 60, time.Minute), discovery.Feed)
	// Live advert numbers are public, like the adverts themselves: registered before the
	// signed-in group so guests and the app's background refresh never need a session.
	v1.Get("/adverts/counts", middleware.DistributedRateLimit(cache, "advert-counts", 120, time.Minute), controllers.NewAdvertReactionController(db).Counts)
	// Comments are public like the adverts; signing in adds "mine" and hides blocked people.
	comments := controllers.NewAdvertCommentController(db, cfg.JWTSecret)
	commentRead := middleware.DistributedRateLimit(cache, "advert-comments-read", 120, time.Minute)
	v1.Get("/adverts/comments/:comment_id/replies", commentRead, comments.Replies)
	v1.Get("/adverts/:kind/:id/comments", commentRead, comments.List)
	// Events (migration 151) are public to browse, like adverts.
	events := controllers.NewEventController(db, cfg.JWTSecret)
	eventRead := middleware.DistributedRateLimit(cache, "events-read", 120, time.Minute)
	v1.Get("/events", eventRead, events.List)
	v1.Get("/events/:id", eventRead, events.Get)
	v1.Post("/discovery/events", middleware.DistributedRateLimit(cache, "discovery-events", 120, time.Minute), discovery.Events)
	v1.Get("/products/:product_id", catalog.GetProduct)
	v1.Get("/products/:product_id/reviews", reviews.ListProductReviews)
	v1.Get("/jobs", marketplaceController.ListJobs)
	v1.Get("/jobs/:job_id", marketplaceController.Job)
	v1.Get("/marketplace/listings", marketplaceController.ListPublicListings)
	v1.Get("/marketplace/nearby", marketplaceController.ListNearbyListings)
	v1.Get("/marketplace/listings/:listing_id", marketplaceController.GetPublicListing)
	v1.Get("/marketplace/listings/:listing_id/reviews", marketplaceController.ListListingReviews)
	v1.Get("/marketplace/listings/:listing_id/availability", marketplaceController.ListAvailability)
	// Switches the app reads at start, so a feature can open without a new app build.
	v1.Get("/features", controllers.Features(cfg.FlightsOpen))
	v1.Get("/marketplace/flights", middleware.DistributedRateLimit(cache, "flight-search", 60, time.Minute), marketplaceController.SearchFlights)
	v1.Get("/marketplace/listings/:listing_id/flights", marketplaceController.ListFlights)
	v1.Get("/marketplace/subscription-plans", marketplaceController.ListPlans)
	v1.Get("/marketplace/providers/:provider_id/profile", middleware.DistributedRateLimit(cache, "provider-profile", 60, time.Minute), marketplaceController.ProviderProfile)
	v1.Get("/public/images/view/*", uploads.PublicImageView)
	v1.Get("/public/videos/view/*", marketplaceController.PublicProviderVideo)
	// Keep a terminating 404 rather than allowing the path to fall through to
	// authenticated route middleware. Controller also guards direct use.
	v1.Post("/dev/login", dev.Login)
	v1.Post("/auth/signup", authRateLimit, passwordAdmission.Handler, authController.Signup)
	v1.Post("/auth/login", authRateLimit, passwordAdmission.Handler, authController.Login)
	v1.Post("/auth/gmail", authRateLimit, authController.Gmail)
	v1.Post("/auth/privy/verify", authRateLimit, authController.VerifyPrivy)
	v1.Post("/auth/resend-verification", authRateLimit, authController.ResendVerification)
	v1.Get("/auth/verify-email", authController.VerifyEmail)
	v1.Post("/auth/forgot-password", authRateLimit, authController.ForgotPassword)
	v1.Get("/auth/reset-password", authController.ResetPasswordPage)
	v1.Post("/auth/reset-password", authRateLimit, passwordAdmission.Handler, authController.ResetPassword)
	v1.Post("/webhooks/ses", sesController.Webhook)
	v1.Post("/payments/flutterwave/webhook", payments.FlutterwaveWebhook)

	v1.Post("/admin/login", authRateLimit, adminPasswordAdmission.Handler, admin.Login)
	v1.Post("/admin/pricing/calculate", controllers.PriceBreakdown)
	adminRoutes := v1.Group("/admin")
	allAdmins := middleware.RequireAdminRoles(cfg, db, "super_admin", "catalog_admin", "support_admin", "moderation_admin", "verification_admin", "listings_admin", "safety_admin", "finance_admin", "ads_admin")
	superOnly := middleware.RequireAdminRoles(cfg, db, "super_admin")
	catalogOnly := middleware.RequireAdminRoles(cfg, db, "super_admin", "catalog_admin")
	supportOnly := middleware.RequireAdminRoles(cfg, db, "super_admin", "catalog_admin", "support_admin")
	// Each narrow role reaches only its own pages; moderation_admin covers all three.
	verificationOnly := middleware.RequireAdminRoles(cfg, db, "super_admin", "catalog_admin", "moderation_admin", "verification_admin")
	listingsOnly := middleware.RequireAdminRoles(cfg, db, "super_admin", "catalog_admin", "moderation_admin", "listings_admin")
	safetyOnly := middleware.RequireAdminRoles(cfg, db, "super_admin", "catalog_admin", "moderation_admin", "safety_admin")
	financeOnly := middleware.RequireAdminRoles(cfg, db, "super_admin", "finance_admin")
	transactionRead := middleware.RequireAdminRoles(cfg, db, "super_admin", "catalog_admin", "finance_admin")
	adsOnly := middleware.RequireAdminRoles(cfg, db, "super_admin", "catalog_admin", "ads_admin")

	adminRoutes.Get("/session", allAdmins, admin.Session)
	adminRoutes.Get("/activity", allAdmins, admin.Activity)
	adminRoutes.Patch("/activity/read-all", allAdmins, admin.MarkAllActivityRead)
	adminRoutes.Patch("/activity/:event_id/read", allAdmins, admin.MarkActivityRead)
	adminRoutes.Get("/overview", catalogOnly, admin.Overview)
	adminRoutes.Get("/business-overview", catalogOnly, admin.BusinessOverview)
	adminRoutes.Get("/subscribers", catalogOnly, admin.Subscribers)
	adminRoutes.Get("/ops/queue-health", catalogOnly, ops.QueueHealth)
	adminRoutes.Get("/ops/video-queue-health", catalogOnly, ops.VideoQueueHealth)
	adminRoutes.Get("/ops/capacity", superOnly, ops.Capacity)
	adminRoutes.Get("/ops/runtime", superOnly, func(c *fiber.Ctx) error {
		c.Set("Cache-Control", "private, no-store")
		var httpMetrics map[string]any
		if len(runtimeSnapshots) > 0 {
			httpMetrics = runtimeSnapshots[0]()
		}
		pool := db.Stat()
		return c.JSON(fiber.Map{"build": buildinfo.Snapshot("api"), "http": httpMetrics, "realtime": realtimeSnapshot(), "password_admission": passwordAdmission.Snapshot(), "play_billing_admission": playAdmission.Snapshot(), "database_pool": fiber.Map{"acquired": pool.AcquiredConns(), "max": pool.MaxConns(), "empty_acquires": pool.EmptyAcquireCount(), "cancelled_acquires": pool.CanceledAcquireCount(), "acquire_wait_ms_total": pool.AcquireDuration().Milliseconds(), "acquire_count": pool.AcquireCount(), "empty_acquire_wait_ms_total": pool.EmptyAcquireWaitTime().Milliseconds()}})
	})
	adminRoutes.Post("/admins", superOnly, admin.CreateAdmin)
	adminRoutes.Patch("/admins/:admin_id", superOnly, admin.UpdateAdminAccess)
	adminRoutes.Get("/admin-access-events", superOnly, admin.AdminAccessEvents)
	adminRoutes.Patch("/admins/:admin_id/password", superOnly, admin.ResetAdminPassword)
	adminRoutes.Delete("/admins/:admin_id", superOnly, admin.DeleteAdmin)
	adminRoutes.Delete("/users/:user_id", superOnly, admin.DeleteUser)
	adminRoutes.Get("/admins", superOnly, admin.ListAdmins)
	adminRoutes.Get("/users", catalogOnly, admin.ListUsers)
	adminRoutes.Get("/orders", catalogOnly, admin.ListOrders)
	adminRoutes.Get("/transactions", transactionRead, admin.ListTransactions)
	adminRoutes.Post("/payments/flutterwave/reconcile", superOnly, payments.AdminReconcileFlutterwavePayment)
	adminRoutes.Get("/jobs", listingsOnly, marketplaceController.AdminJobs)
	adminRoutes.Get("/jobs/:job_id", listingsOnly, marketplaceController.AdminJob)
	adminRoutes.Post("/jobs/:job_id/moderation", listingsOnly, marketplaceController.ModerateJob)
	adminRoutes.Get("/providers", verificationOnly, marketplaceController.AdminListProviders)
	adminRoutes.Get("/providers/:provider_id/verification-documents", verificationOnly, marketplaceController.AdminListVerificationDocuments)
	adminRoutes.Patch("/providers/:provider_id/verification-documents/:document_id", verificationOnly, marketplaceController.AdminReviewVerificationDocument)
	adminRoutes.Get("/providers/:provider_id/vehicle", verificationOnly, marketplaceController.AdminVehicle)
	adminRoutes.Patch("/providers/:provider_id/vehicle", verificationOnly, marketplaceController.AdminVehicle)
	adminRoutes.Patch("/providers/:provider_id/verification", verificationOnly, marketplaceController.AdminVerifyProvider)
	adminRoutes.Get("/provider-listings", listingsOnly, marketplaceController.AdminListListings)
	adminRoutes.Patch("/provider-listings/:listing_id/moderation", listingsOnly, marketplaceController.AdminModerateListing)
	adminRoutes.Get("/merchant-products", listingsOnly, marketplaceController.AdminListMerchantProducts)
	adminRoutes.Patch("/merchant-products/:product_id/moderation", listingsOnly, marketplaceController.AdminModerateMerchantProduct)
	adminRoutes.Get("/provider-subscription-plans", superOnly, marketplaceController.AdminListPlans)
	adminRoutes.Get("/provider-subscription-access", superOnly, marketplaceController.AdminProviderSubscriptionAccess)
	adminRoutes.Put("/provider-subscription-access", superOnly, marketplaceController.AdminSetProviderSubscriptionAccess)
	adminRoutes.Post("/provider-subscription-plans", superOnly, marketplaceController.AdminUpsertPlan)
	adminRoutes.Post("/provider-subscription-plans/:plan_id/price", superOnly, marketplaceController.AdminChangePlanPrice)
	adminRoutes.Get("/provider-gateway-subscriptions", superOnly, marketplaceController.AdminListGatewaySubscriptions)
	adminRoutes.Post("/provider-gateway-subscriptions/:subscription_id/cancel", superOnly, marketplaceController.AdminCancelGatewaySubscription)
	adminRoutes.Delete("/provider-subscription-plans/:plan_id", superOnly, marketplaceController.AdminDeactivatePlan)
	adminRoutes.Post("/provider-subscriptions/reconcile", superOnly, payments.AdminReconcileProviderSubscription)
	adminRoutes.Post("/uploads/presign", catalogOnly, uploads.AdminPresign)
	adminRoutes.Get("/merchant-fulfillments", catalogOnly, marketplaceController.AdminListMerchantFulfillments)
	// Auto-confirm is a settlement safeguard, not a delivery operation.
	adminRoutes.Post("/deliveries/auto-confirm", superOnly, ops.AutoConfirmDeliveries)

	launch := controllers.NewLaunchController(db)
	adminRoutes.Get("/launch", superOnly, launch.Status)
	adminRoutes.Put("/launch", superOnly, launch.SetLaunch)
	adminRoutes.Put("/launch/load", superOnly, launch.SetLoad)
	videoStorage := controllers.NewVideoStorageController(db, cfg)
	adminRoutes.Get("/videos/storage", superOnly, videoStorage.Status)
	adminRoutes.Put("/videos/storage", superOnly, videoStorage.Set)
	adminRoutes.Get("/videos/unused", superOnly, videoStorage.Unused)
	adminRoutes.Get("/signup-mode", superOnly, waitlist.AdminSignupMode)
	adminRoutes.Put("/signup-mode", superOnly, waitlist.AdminSetSignupMode)
	adminRoutes.Post("/waitlist/approve-oldest", superOnly, waitlist.AdminApproveWaitlist)
	adminRoutes.Get("/waitlist", superOnly, waitlist.AdminList)
	adminRoutes.Get("/waitlist/export", superOnly, waitlist.AdminExport)
	adminRoutes.Get("/xp/withdrawals", financeOnly, xpController.AdminListWithdrawals)
	adminRoutes.Patch("/xp/withdrawals/:withdrawal_id", financeOnly, xpController.AdminReviewWithdrawal)
	adminRoutes.Get("/support/tickets", supportOnly, supportController.AdminListTickets)
	adminRoutes.Get("/messaging/preferences", supportOnly, messageReceipts.Preferences)
	adminRoutes.Patch("/messaging/preferences", supportOnly, messageReceipts.SavePreferences)
	adminRoutes.Get("/messaging/receipts", supportOnly, messageReceipts.Status)
	adminRoutes.Post("/messaging/receipts", supportOnly, messageReceipts.Acknowledge)
	adminRoutes.Post("/messaging/deliveries", supportOnly, messageReceipts.BatchDelivered)
	adminRoutes.Get("/discovery/summary", adsOnly, discovery.AdminSummary)
	adminRoutes.Get("/community/reports", safetyOnly, privateCommunity, communityController.Reports)
	adminRoutes.Get("/safety/holds", safetyOnly, safetyController.AdminHolds)
	adminRoutes.Post("/safety/holds/:user_id/clear", safetyOnly, safetyController.AdminClearHold)
	adminRoutes.Get("/community/reports/:report_id/messages", safetyOnly, privateCommunity, communityController.ReportMessages)
	adminRoutes.Post("/community/reports/:report_id/resolve", safetyOnly, privateCommunity, communityController.ResolveReport)
	adminRoutes.Get("/events/reports", safetyOnly, events.AdminReports)
	adminRoutes.Post("/events/:id/:action", safetyOnly, events.AdminDecide)
	adminRoutes.Get("/support/tickets/:ticket_id/messages", supportOnly, supportController.AdminGetTicketMessages)
	adminRoutes.Post("/support/tickets/:ticket_id/read", supportOnly, supportController.AdminMarkTicketRead)
	adminRoutes.Post("/support/tickets/:ticket_id/reply", supportOnly, supportController.AdminReply)
	adminRoutes.Post("/support/tickets/:ticket_id/close", supportOnly, supportController.AdminCloseTicket)
	adminRoutes.Get("/analytics/overview", catalogOnly, analyticsController.GetOverview)
	adminRoutes.Get("/analytics/daily-sales", catalogOnly, analyticsController.GetDailySales)
	adminRoutes.Get("/analytics/complaints", safetyOnly, analyticsController.ListComplaints)
	adminRoutes.Post("/analytics/complaints", safetyOnly, analyticsController.CreateComplaint)
	adminRoutes.Post("/analytics/complaints/:complaint_id/resolve", safetyOnly, analyticsController.ResolveComplaint)
	adminRoutes.Get("/analytics/profit-loss", superOnly, analyticsController.GetProfitLoss)

	// Register every admin endpoint before the broad customer auth group.
	v1.Get("/referrals/validate", authRateLimit, referralController.Validate)
	connectionHandlers := []fiber.Handler{realtime.HandshakeGate(cache, 20), middleware.RequireAuth(cfg, db), middleware.DistributedUserRateLimit(cache, "realtime-connect", 30, time.Minute)}
	connectionHandlers = append(connectionHandlers, realtimeSockets.Handlers()...)
	v1.Get("/realtime", connectionHandlers...)
	authed := v1.Group("", middleware.RequireAuth(cfg, db))
	authed.Get("/messaging/preferences", messageReceipts.Preferences)
	authed.Patch("/messaging/preferences", messageReceipts.SavePreferences)
	authed.Get("/messaging/receipts", messageReceipts.Status)
	authed.Post("/messaging/receipts", messageReceipts.Acknowledge)
	authed.Post("/messaging/deliveries", messageReceipts.BatchDelivered)
	authed.Use("/chat", privateCommunity)
	communityWrite := middleware.DistributedRateLimit(cache, "community-write", 60, time.Minute)
	authed.Get("/chat/profile", communityController.Profile)
	authed.Get("/chat/town-hall", communityController.HallList)
	authed.Get("/chat/town-hall/activity", communityController.HallActivity)
	authed.Post("/chat/town-hall", communityWrite, communityController.HallCreate)
	authed.Post("/chat/town-hall/videos/stream-upload", communityWrite, communityController.HallVideoUpload)
	authed.Get("/chat/town-hall/videos/status", communityController.HallVideoStatus)
	authed.Get("/chat/town-hall/:room_id", communityController.HallDetail)
	authed.Post("/chat/town-hall/:room_id/apply", communityWrite, communityController.HallApply)
	authed.Post("/chat/town-hall/:room_id/providers/:provider_id", communityWrite, communityController.HallMembership)
	authed.Post("/chat/town-hall/:room_id/offers", communityWrite, communityController.HallOffer)
	authed.Post("/chat/town-hall/:room_id/choose", communityWrite, communityController.HallChoose)
	authed.Post("/chat/town-hall/:room_id/close", communityWrite, communityController.HallClose)
	authed.Post("/chat/blocks/:user_id", communityWrite, communityController.Block)
	authed.Get("/chat/blocks", communityController.Blocked)
	authed.Delete("/chat/blocks/:user_id", communityWrite, communityController.Block)
	authed.Get("/chat/inbox", communityController.Inbox)
	authed.Get("/chat/conversations/:conversation_id/messages", communityController.Messages)
	authed.Post("/chat/conversations/:conversation_id/messages", communityWrite, communityController.Send)
	authed.Post("/chat/conversations/:conversation_id/read", communityWrite, communityController.MarkRead)
	authed.Post("/chat/conversations/:conversation_id/reports", communityWrite, communityController.Report)
	safetyLimit := middleware.DistributedUserRateLimit(cache, "safety", 20, time.Minute)
	authed.Get("/safety/status", safetyController.Status)
	authed.Post("/safety/reports", safetyLimit, safetyController.Report)
	authed.Post("/safety/check", safetyLimit, safetyController.Check)
	// Ask ATL: a few questions a minute and 40 a day per person keep the AI cost bounded.
	authed.Post("/assistant/ask", middleware.DistributedUserRateLimit(cache, "assistant", 6, time.Minute), middleware.DistributedUserRateLimit(cache, "assistant-day", 40, 24*time.Hour), assistantController.Ask)
	authed.Get("/auth/session", authController.Session)
	authed.Get("/profile/bootstrap", orders.BootstrapProfile)
	authed.Post("/checkout/quote", orders.QuoteCheckout)
	authed.Post("/checkout/quotes/:order_id/release-xp", orders.ReleaseXPQuote)
	authed.Get("/orders", orders.ListOrders)
	authed.Get("/orders/:order_id/tracking", orders.Tracking)
	authed.Get("/orders/:order_id/payment-status", orders.PaymentStatus)
	authed.Get("/payments/options", payments.PaymentOptions)
	authed.Get("/payments/history", payments.BuyerPaymentHistory)
	authed.Post("/orders/:order_id/confirm-receipt", ops.ConfirmReceipt)
	authed.Post("/orders/:order_id/review-reward/claim", ops.ClaimReviewReward)
	authed.Post("/payments/flutterwave/checkout", payments.FlutterwaveCheckout)
	authed.Post("/payments/flutterwave/verify", payments.VerifyFlutterwavePayment)
	authed.Post("/payments/tokenized-charge", payments.TokenizedCharge)
	authed.Post("/uploads/presign", uploads.UserPresign)
	authed.Get("/products/:product_id/reviews/mine", reviews.MyProductReview)
	authed.Put("/products/:product_id/reviews", reviews.UpsertProductReview)
	authed.Get("/notifications", notifications.List)
	authed.Get("/notifications/unread-count", notifications.UnreadCount)
	authed.Get("/notifications/activity", notifications.Activity)
	authed.Patch("/notifications/read-all", notifications.MarkAllRead)
	authed.Patch("/notifications/:notification_id/read", notifications.MarkRead)
	authed.Post("/notifications/push-token", notifications.RegisterPushToken)
	authed.Get("/notifications/web-push/key", webPush.PublicKey)
	authed.Post("/notifications/web-push", webPush.Register)
	authed.Delete("/notifications/web-push", webPush.Unregister)
	authed.Post("/notifications/web-push/test", webPush.Test)
	authed.Get("/notifications/web-push/test/:delivery_id", webPush.TestStatus)
	authed.Post("/notifications/test-push", notifications.TestPush)
	authed.Get("/notifications/test-push/:notification_id", notifications.TestPushStatus)
	authed.Delete("/notifications/push-token", notifications.UnregisterPushToken)

	// Provider marketplace. Providers authenticate through the verified buyer
	// identity system but operate through a separate organization membership;
	// none of these routes grant administrator privileges.
	authed.Post("/providers/onboarding", marketplaceController.Onboard)
	authed.Get("/providers/payout-banks", marketplaceController.ListPayoutBanks)
	authed.Get("/providers/me", marketplaceController.MyProvider)
	authed.Get("/providers/me/entitlements", marketplaceController.ProviderEntitlements)
	authed.Get("/providers/me/discovery", discovery.ProviderSummary)
	authed.Put("/providers/me/discovery", discovery.ProviderSettings)
	authed.Patch("/providers/me", marketplaceController.UpdateMyProvider)
	authed.Put("/providers/me/media", marketplaceController.UpdateProviderMedia)
	authed.Get("/providers/me/driver-availability", marketplaceController.DriverAvailability)
	authed.Put("/providers/me/driver-availability", marketplaceController.DriverAvailability)
	authed.Delete("/providers/me/driver-availability", marketplaceController.DriverAvailability)
	authed.Get("/providers/me/vehicle", marketplaceController.MyVehicle)
	authed.Put("/providers/me/vehicle", middleware.DistributedRateLimit(cache, "driver-vehicle", 20, time.Hour), marketplaceController.MyVehicle)
	authed.Get("/marketplace/drivers/nearby", marketplaceController.NearbyDrivers)
	authed.Get("/marketplace/drivers/:listing_id/safety-profile", marketplaceController.DriverSafetyProfile)
	authed.Post("/providers/me/payout-account", marketplaceController.ConfigurePayoutAccount)
	authed.Post("/providers/me/uploads/presign", marketplaceController.PresignProviderUpload)
	authed.Get("/providers/me/verification-documents", marketplaceController.ListVerificationDocuments)
	authed.Post("/providers/me/verification-documents", marketplaceController.AddVerificationDocument)
	authed.Get("/providers/me/listings", marketplaceController.ListMyListings)
	authed.Get("/providers/me/listings/:listing_id", marketplaceController.GetMyListing)
	authed.Post("/providers/me/listings", marketplaceController.CreateListing)
	authed.Patch("/providers/me/listings/:listing_id", marketplaceController.UpdateListing)
	authed.Delete("/providers/me/listings/:listing_id", marketplaceController.ArchiveListing)
	authed.Post("/providers/me/listings/:listing_id/submit", marketplaceController.SubmitListing)
	authed.Get("/providers/me/products", marketplaceController.ListMyMerchantProducts)
	authed.Post("/providers/me/products", marketplaceController.CreateMerchantProduct)
	authed.Patch("/providers/me/products/:product_id", marketplaceController.UpdateMerchantProduct)
	authed.Delete("/providers/me/products/:product_id", marketplaceController.ArchiveMerchantProduct)
	authed.Post("/providers/me/products/:product_id/submit", marketplaceController.SubmitMerchantProduct)
	authed.Get("/providers/me/merchant-orders", marketplaceController.ListMyMerchantOrders)
	authed.Patch("/providers/me/merchant-orders/fulfillment/bulk", marketplaceController.BulkTransitionMerchantOrders)
	authed.Patch("/providers/me/merchant-orders/:order_id/fulfillment", marketplaceController.TransitionMerchantOrder)
	authed.Get("/providers/me/manifests", marketplaceController.ListMerchantManifests)
	authed.Post("/providers/me/manifests", marketplaceController.CreateMerchantManifest)
	authed.Get("/providers/me/manifests/:manifest_id", marketplaceController.GetMerchantManifest)
	authed.Patch("/providers/me/manifests/:manifest_id", marketplaceController.TransitionMerchantManifest)
	authed.Post("/providers/me/listings/:listing_id/availability", marketplaceController.UpsertAvailability)
	authed.Get("/providers/me/listings/:listing_id/flights", marketplaceController.MyFlights)
	authed.Post("/providers/me/listings/:listing_id/flights", marketplaceController.SaveFlight)
	authed.Put("/providers/me/listings/:listing_id/flights/:route_id", marketplaceController.SaveFlight)
	authed.Delete("/providers/me/listings/:listing_id/flights/:route_id", marketplaceController.DeleteFlight)
	authed.Get("/providers/me/requests", marketplaceController.ListProviderRequests)
	authed.Patch("/providers/me/requests/:request_id", marketplaceController.UpdateProviderRequest)
	authed.Get("/providers/me/notifications", marketplaceController.ListProviderNotifications)
	authed.Patch("/providers/me/notifications/read-all", marketplaceController.MarkProviderNotificationsRead)
	authed.Patch("/providers/me/notifications/:notification_id/read", marketplaceController.MarkProviderNotificationRead)
	authed.Get("/providers/me/conversations", marketplaceController.ListProviderConversations)
	authed.Get("/providers/me/conversations/:conversation_id/messages", marketplaceController.ProviderConversationMessages)
	authed.Post("/providers/me/conversations/:conversation_id/read", marketplaceController.ProviderMarkConversationRead)
	authed.Post("/providers/me/conversations/:conversation_id/messages", marketplaceController.SendProviderConversationMessage)
	authed.Post("/providers/me/transport-role", marketplaceController.SelectTransportRole)
	authed.Post("/providers/me/flight-seller", marketplaceController.SetFlightSeller)
	authed.Post("/providers/me/subscription-checkout", marketplaceController.SubscriptionCheckout)
	authed.Get("/providers/me/subscription-renewal", marketplaceController.ProviderRenewalStatus)
	authed.Get("/providers/me/jobs/allowance", marketplaceController.JobAllowance)
	authed.Get("/providers/me/jobs", marketplaceController.ProviderJobs)
	authed.Post("/providers/me/jobs", marketplaceController.SaveJob)
	authed.Get("/providers/me/jobs/:job_id", marketplaceController.ProviderJob)
	authed.Put("/providers/me/jobs/:job_id", marketplaceController.SaveJob)
	authed.Post("/providers/me/jobs/:job_id/status", marketplaceController.TransitionJob)
	authed.Post("/jobs/:job_id/applications", marketplaceController.ApplyJob)
	authed.Get("/jobs/:job_id/application", marketplaceController.JobApplication)
	authed.Post("/jobs/:job_id/clicks", marketplaceController.JobClick)
	authed.Post("/jobs/:job_id/reports", marketplaceController.ReportJob)
	authed.Get("/providers/me/post-policy", marketplaceController.ProviderPostPolicy)
	authed.Post("/providers/me/images/complete", marketplaceController.CompleteProviderImage)
	authed.Get("/providers/me/images/status", marketplaceController.ProviderImageStatus)
	authed.Post("/providers/me/videos/complete", marketplaceController.CompletePostVideo)
	authed.Get("/providers/me/videos/status", marketplaceController.ProviderVideoStatus)
	authed.Post("/providers/me/videos/stream-upload", marketplaceController.StreamVideoUpload)
	authed.Get("/providers/me/videos", marketplaceController.ListProviderVideos)
	authed.Post("/providers/me/subscription-renewal", marketplaceController.ProviderManageRenewal)
	authed.Post("/providers/me/subscription-confirm", payments.ConfirmProviderSubscription)
	authed.Post("/providers/me/subscription-checkout/cancel", payments.CancelUnpaidProviderCheckout)
	authed.Get("/providers/me/play-billing", playBilling.Catalog)
	authed.Post("/providers/me/play-billing/prepare", playRateLimit, playAdmission.Handler, playBilling.Prepare)
	authed.Post("/providers/me/play-billing/verify", playRateLimit, playAdmission.Handler, playBilling.Verify)
	authed.Get("/marketplace/requests", marketplaceController.ListMyRequests)
	authed.Get("/marketplace/providers/:provider_id/contact-access", marketplaceController.BusinessContactAccess)
	authed.Post("/marketplace/listings/:listing_id/contact", marketplaceController.RevealContact)
	authed.Post("/marketplace/listings/:listing_id/requests", marketplaceController.CreateRequest)
	authed.Put("/marketplace/listings/:listing_id/review", marketplaceController.UpsertListingReview)
	authed.Get("/marketplace/listings/:listing_id/review/mine", marketplaceController.MyListingReview)
	helpful := controllers.NewReviewHelpfulController(db)
	helpfulLimit := middleware.DistributedRateLimit(cache, "review-helpful", 60, time.Minute)
	authed.Get("/users/:user_id/profile", middleware.DistributedRateLimit(cache, "user-profile", 60, time.Minute), marketplaceController.UserProfile)
	authed.Get("/reviews/helpful/mine", helpful.Mine)
	authed.Post("/reviews/:kind/:review_id/helpful", helpfulLimit, helpful.Mark)
	authed.Delete("/reviews/:kind/:review_id/helpful", helpfulLimit, helpful.Unmark)
	reactions := controllers.NewAdvertReactionController(db)
	reactionLimit := middleware.DistributedRateLimit(cache, "advert-reactions", 120, time.Minute)
	authed.Get("/adverts/reactions/mine", reactionLimit, reactions.Mine)
	authed.Get("/adverts/saved", reactionLimit, reactions.Saved)
	// Registered before the heart/save routes, whose ":reaction" would match "comments".
	commentWrite := middleware.DistributedRateLimit(cache, "advert-comments-write", 20, time.Minute)
	authed.Post("/adverts/comments/:comment_id/report", commentWrite, comments.Report)
	authed.Post("/adverts/comments/:comment_id/vote", reactionLimit, comments.Vote)
	authed.Delete("/adverts/comments/:comment_id", commentWrite, comments.Remove)
	authed.Post("/adverts/:kind/:id/comments", commentWrite, comments.Create)
	authed.Post("/adverts/:kind/:id/:reaction", reactionLimit, reactions.Add)
	authed.Delete("/adverts/:kind/:id/:reaction", reactionLimit, reactions.Remove)
	eventWrite := middleware.DistributedRateLimit(cache, "events-write", 30, time.Minute)
	authed.Get("/me/events/going", eventRead, events.MyGoing)
	authed.Get("/providers/me/events", eventRead, events.Mine)
	authed.Post("/events", eventWrite, events.Create)
	authed.Put("/events/:id", eventWrite, events.Update)
	authed.Delete("/events/:id", eventWrite, events.Remove)
	authed.Post("/events/:id/going", reactionLimit, events.Going)
	authed.Delete("/events/:id/going", reactionLimit, events.Going)
	authed.Post("/events/:id/report", eventWrite, events.Report)
	authed.Post("/marketplace/listings/:listing_id/reports", marketplaceController.ReportListing)
	authed.Post("/marketplace/listings/:listing_id/conversations", marketplaceController.StartProviderConversation)
	authed.Post("/marketplace/products/:product_id/conversations", marketplaceController.StartProductConversation)
	authed.Post("/marketplace/chat-images/presign", marketplaceController.PresignChatImage)
	authed.Get("/marketplace/conversations", marketplaceController.ListBuyerConversations)
	authed.Get("/marketplace/conversations/:conversation_id/messages", marketplaceController.BuyerConversationMessages)
	authed.Post("/marketplace/conversations/:conversation_id/read", marketplaceController.BuyerMarkConversationRead)
	authed.Post("/marketplace/conversations/:conversation_id/messages", marketplaceController.SendBuyerConversationMessage)

	// XP System
	authed.Post("/xp/daily-login", xpController.ClaimDailyLogin)
	authed.Get("/xp/balance", xpController.GetBalance)
	authed.Get("/referrals/me", referralController.Mine)
	authed.Post("/referrals/me/custom-code", authRateLimit, referralController.Customize)
	authed.Get("/xp/history", xpController.GetHistory)
	authed.Get("/xp/withdrawals", xpController.ListWithdrawals)
	authed.Post("/xp/withdrawals", xpController.RequestWithdrawal)
	authed.Post("/orders/:order_id/xp-award", xpController.AwardPurchaseXP)

	// Support Tickets
	authed.Post("/support/tickets", supportController.CreateTicket)
	authed.Get("/support/tickets", supportController.ListMyTickets)
	authed.Get("/support/tickets/:ticket_id/messages", supportController.GetTicketMessages)
	authed.Post("/support/tickets/:ticket_id/read", supportController.MarkTicketRead)
	authed.Post("/support/tickets/:ticket_id/reply", supportController.UserReply)

	// Admin Support Tickets

	// Analytics (Admin I and Super Admin)

	// Profit/Loss (Super Admin only)

	// Profile
	productTours := controllers.NewProductTourController(db)
	authed.Get("/tours/seen", productTours.Seen)
	authed.Post("/tours/:kind/seen", middleware.DistributedRateLimit(cache, "product-tours", 30, time.Minute), productTours.MarkSeen)
	authed.Get("/profile", profileController.GetProfile)
	authed.Put("/profile", profileController.UpdateProfile)
	return realtimeSnapshot
}
