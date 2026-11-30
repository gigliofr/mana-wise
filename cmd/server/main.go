package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gigliofr/mana-wise/api"
	"github.com/gigliofr/mana-wise/api/middleware"
	"github.com/gigliofr/mana-wise/config"
	"github.com/gigliofr/mana-wise/domain"
	"github.com/gigliofr/mana-wise/infrastructure/analytics"
	"github.com/gigliofr/mana-wise/infrastructure/cache"
	"github.com/gigliofr/mana-wise/infrastructure/circuitbreaker"
	"github.com/gigliofr/mana-wise/infrastructure/llm"
	"github.com/gigliofr/mana-wise/infrastructure/logging"
	"github.com/gigliofr/mana-wise/infrastructure/mongodb"
	"github.com/gigliofr/mana-wise/infrastructure/notifications"
	"github.com/gigliofr/mana-wise/infrastructure/ota"
	"github.com/gigliofr/mana-wise/infrastructure/scryfall"
	"github.com/gigliofr/mana-wise/usecase"

	"github.com/gigliofr/gokit/analyticsx"
	"github.com/gigliofr/gokit/notifyx"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	// ── Structured logging ───────────────────────────────────────────────────
	logger := logging.InitLogger(os.Getenv("LOG_LEVEL"), cfg.Server.Environment)
	slog.SetDefault(logger)

	log.Printf("🔧 Environment: %s | Port: %s", cfg.Server.Environment, cfg.Server.Port)
	log.Printf("🔎 Mongo target: %s", sanitizeMongoURI(cfg.MongoDB.URI))
	logConfigChecklist(cfg)

	// Avvisi operativi su Telegram (OPS_TELEGRAM_BOT_TOKEN / OPS_TELEGRAM_CHAT_ID).
	ops := notifyx.OpsFromEnv("mana-wise")
	api.PanicHook = ops.PanicHook()
	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()

	// ── MongoDB ──────────────────────────────────────────────────────────────
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	mongoClient, connectedAttempt, retryCount, err := connectMongoWithRetry(ctx, cfg.MongoDB, 3, 2*time.Second)
	if err != nil {
		ops.Error("mongo-init", "avvio fallito: MongoDB non raggiungibile", err)
		ops.Flush()
		log.Fatalf("MongoDB connection failed: %v", err)
	}
	ops.Watch(watchCtx, "MongoDB", time.Minute, mongoClient.Ping)
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if err := mongoClient.Disconnect(shutdownCtx); err != nil {
			log.Printf("MongoDB disconnect error: %v", err)
		}
	}()
	log.Printf("✅ MongoDB connected (attempt=%d, retries=%d)", connectedAttempt, retryCount)

	// ── Repositories ─────────────────────────────────────────────────────────
	setupCtx := context.Background()

	// MongoDB circuit breaker: must be set before the repositories are built,
	// because each repository captures it at construction time.
	mongoCB := mongodb.NewCircuitBreakerForMongoDB(logger)
	mongodb.SetDefaultCircuitBreaker(mongoCB)

	cardRepo, err := mongodb.NewCardRepository(setupCtx, mongoClient)
	if err != nil {
		log.Fatalf("card repo: %v", err)
	}
	userRepo, err := mongodb.NewUserRepository(setupCtx, mongoClient)
	if err != nil {
		log.Fatalf("user repo: %v", err)
	}
	deckRepo, err := mongodb.NewDeckRepository(setupCtx, mongoClient)
	if err != nil {
		log.Fatalf("deck repo: %v", err)
	}
	passwordResetTokenRepo, err := mongodb.NewPasswordResetTokenRepository(setupCtx, mongoClient)
	if err != nil {
		log.Fatalf("password reset token repo: %v", err)
	}
	sharedAnalysisLinkRepo := mongodb.NewSharedAnalysisLinkRepositoryMongo(mongoClient.Database())
	log.Println("✅ Repositories ready")

	mailer := notifications.NewEmailSenderFromEnv()
	if ok, reason := notifications.EmailSenderConfigStatus(); ok {
		log.Println("✅ SMTP notifications enabled")
	} else {
		log.Printf("⚠️  SMTP notifications disabled (%s)", reason)
	}

	// ── Scryfall client ───────────────────────────────────────────────────────
	scryfallClient := scryfall.NewClient(
		cfg.Scryfall.BaseURL,
		cfg.Scryfall.Timeout,
		cfg.Scryfall.RateLimit,
	)

	// ── Use cases ────────────────────────────────────────────────────────────
	analysisCache := cache.New()
	legalityCache := cache.New()
	analyzeUC := usecase.NewAnalyzeDeckUseCase(scryfallClient, cardRepo, cfg.Worker.PoolSize).WithCache(analysisCache, 30*time.Minute)
	resolveCardUC := usecase.NewResolveCardByNameUseCase(scryfallClient, cardRepo)
	sideboardUC := usecase.NewSideboardCoachUseCase(cardRepo)
	mulliganUC := usecase.NewMulliganAssistantUseCase(cardRepo)
	matchupUC := usecase.NewMatchupSimulatorUseCase(cardRepo)
	deckClassifyUC := usecase.NewDeckClassifierUseCase(cardRepo)
	commanderBracketUC := usecase.NewCommanderBracketUseCase(&cfg.CommanderBrackets)
	// Keep the Game Changers list in sync with Scryfall (is:gamechanger); the
	// built-in February 2026 list is used until the first successful sync.
	gcSyncCtx, stopGCSync := context.WithCancel(context.Background())
	defer stopGCSync()
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("GAME_CHANGERS_SYNC")), "false") {
		go usecase.RunGameChangerSync(gcSyncCtx, scryfallClient, commanderBracketUC, 24*time.Hour, log.Printf)
	}
	legalityEvaluator := usecase.NewLegalityEvaluator(legalityCache, 30*time.Minute)

	// EDH Power Level Scoring
	impactScoreUC := &usecase.ImpactScoreUseCase{
		Weights: domain.DefaultImpactWeights(),
	}
	powerLevelUC := &usecase.PowerLevelUseCase{}
	scoreUC := usecase.NewScoreUseCase(impactScoreUC, powerLevelUC)

	var embedBatchUC *usecase.EmbedBatchUseCase
	var otaUC *usecase.OTAUpdateUseCase
	log.Printf("✅ Worker pool size: %d", cfg.Worker.PoolSize)

	// ── LLM connector (optional) ─────────────────────────────────────────────
	var primaryLLM *llm.Connector
	if cfg.LLM.APIKey != "" {
		primaryLLM = llm.NewConnector(
			cfg.LLM.Provider,
			cfg.LLM.APIKey,
			cfg.LLM.BaseURL,
			cfg.LLM.Model,
			cfg.LLM.MaxTokens,
			cfg.LLM.Timeout,
			cfg.LLM.CacheTTL,
		)
		log.Printf("✅ Primary LLM ready (provider: %s, model: %s)", cfg.LLM.Provider, cfg.LLM.Model)
	} else {
		if cfg.LLM.Provider == "gemini" {
			log.Println("⚠️  GEMINI_API_KEY not set — primary AI provider disabled")
		} else {
			log.Println("⚠️  OPENAI_API_KEY not set — primary AI provider disabled")
		}
	}

	var secondaryLLM *llm.Connector
	if cfg.LLM.SecondaryProvider != "" {
		if cfg.LLM.SecondaryAPIKey != "" {
			secondaryLLM = llm.NewConnector(
				cfg.LLM.SecondaryProvider,
				cfg.LLM.SecondaryAPIKey,
				cfg.LLM.SecondaryBaseURL,
				cfg.LLM.SecondaryModel,
				cfg.LLM.MaxTokens,
				cfg.LLM.Timeout,
				cfg.LLM.CacheTTL,
			)
			log.Printf("✅ Secondary LLM ready (provider: %s, model: %s)", cfg.LLM.SecondaryProvider, cfg.LLM.SecondaryModel)
		} else {
			log.Printf("⚠️  LLM secondary provider configured (%s) but API key is missing", cfg.LLM.SecondaryProvider)
		}
	}

	if primaryLLM != nil && cfg.LLM.Provider == "openai" {
		embedBatchUC = usecase.NewEmbedBatchUseCase(cardRepo, primaryLLM, cfg.Worker.PoolSize)
	} else if secondaryLLM != nil && cfg.LLM.SecondaryProvider == "openai" {
		embedBatchUC = usecase.NewEmbedBatchUseCase(cardRepo, secondaryLLM, cfg.Worker.PoolSize)
	}

	aiSuggester := usecase.NewAISuggester(cfg.LLM.AIMode, primaryLLM, secondaryLLM, cfg.LLM.InternalRulesEnabled).
		WithFallbackPolicy(cfg.LLM.FallbackOnStatus, cfg.LLM.FallbackOnTimeout)
	log.Printf("✅ AI suggester ready (mode: %s, internal_rules: %t)", cfg.LLM.AIMode, cfg.LLM.InternalRulesEnabled)
	log.Printf("✅ AI fallback policy: statuses=%v timeout_fallback=%t timeout=%s secondary=%s", cfg.LLM.FallbackOnStatus, cfg.LLM.FallbackOnTimeout, cfg.LLM.Timeout, cfg.LLM.SecondaryProvider)

	// ── Analytics tracker (optional) ─────────────────────────────────────────
	var baseTracker domain.AnalyticsTracker = domain.NoopAnalyticsTracker{}
	if cfg.Analytics.Provider == "posthog" && cfg.Analytics.APIKey != "" {
		baseTracker = analytics.NewPostHogTracker(cfg.Analytics.APIKey, cfg.Analytics.Host)
		log.Println("✅ Analytics tracker enabled (PostHog)")
	} else {
		log.Println("ℹ️  Analytics tracker disabled")
	}
	runtimeMetrics := analytics.NewRuntimeMetricsTracker(baseTracker)
	var tracker domain.AnalyticsTracker = runtimeMetrics

	// Observe the MongoDB circuit breaker (created before the repositories).
	// Register a combined state-change callback: log + runtime metrics.
	mongoCB.AddStateChangeCallback(func(from, to circuitbreaker.State) {
		// Logging
		logger.Warn("circuit breaker state change",
			slog.String("service", "mongodb"),
			slog.String("from", string(from)),
			slog.String("to", string(to)),
		)

		// Metrics
		switch to {
		case circuitbreaker.StateOpen:
			runtimeMetrics.RecordCircuitBreakerOpen()
		case circuitbreaker.StateHalfOpen:
			runtimeMetrics.RecordCircuitBreakerHalfOpen()
		case circuitbreaker.StateClosed:
			runtimeMetrics.RecordCircuitBreakerClosed()
		}
	})

	// Wire cache metrics callbacks to runtime metrics tracker (increment counters asynchronously).
	analysisCache.SetCallbacks(runtimeMetrics.RecordCacheHit, runtimeMetrics.RecordCacheMiss)
	legalityCache.SetCallbacks(runtimeMetrics.RecordCacheHit, runtimeMetrics.RecordCacheMiss)

	// Start janitor goroutines for caches (evict expired entries periodically).
	analysisCacheDone := make(chan struct{})
	legalityCacheDone := make(chan struct{})
	analysisCache.StartJanitor(1*time.Minute, analysisCacheDone)
	legalityCache.StartJanitor(1*time.Minute, legalityCacheDone)

	// ── OTA storage/use case ────────────────────────────────────────────────
	otaRepo, err := ota.NewStorageRepository(cfg.OTA.StorageDir)
	if err != nil {
		log.Fatalf("ota storage: %v", err)
	}
	otaUC = usecase.NewOTAUpdateUseCase(otaRepo)

	// ── Rate limiter for expensive endpoints (single shared instance) ───────
	rateLimiter := middleware.NewRateLimiter(10 * time.Minute)

	// ── Cache for rendered share PDFs (keyed by token + deck version) ───────
	sharePDFCache := cache.New()
	sharePDFCacheDone := make(chan struct{})
	sharePDFCache.StartJanitor(5*time.Minute, sharePDFCacheDone)

	// ── Router ───────────────────────────────────────────────────────────────
	router := api.NewRouter(api.RouterDeps{
		RateLimiter:            rateLimiter,
		SharePDFCache:          sharePDFCache,
		SharedAnalysisLinkRepo: sharedAnalysisLinkRepo,
		CardRepo:               cardRepo,
		UserRepo:               userRepo,
		DeckRepo:               deckRepo,
		AnalyzeUC:              analyzeUC,
		LegalityEvaluator:      legalityEvaluator,
		SideboardUC:            sideboardUC,
		MulliganUC:             mulliganUC,
		MatchupUC:              matchupUC,
		DeckClassifyUC:         deckClassifyUC,
		CommanderBracketUC:     commanderBracketUC,
		ScoreUC:                scoreUC,
		ImpactScoreUC:          impactScoreUC,
		AISuggester:            aiSuggester,
		EmbedBatchUC:           embedBatchUC,
		ResolveCardUC:          resolveCardUC,
		OTAUC:                  otaUC,
		Analytics:              tracker,
		AnalyticsMetrics:       runtimeMetrics,
		PasswordResetRepo:      passwordResetTokenRepo,
		Mailer:                 mailer,
		JWTSecret:              cfg.JWT.Secret,
		SessionTTLMinutes:      cfg.JWT.SessionTTLMinutes,
		RefreshTTLMinutes:      cfg.JWT.RefreshTTLMinutes,
	})

	siteAnalytics := analyticsx.FromEnv(slog.Default())
	defer siteAnalytics.Close(context.Background())

	// ── HTTP server ───────────────────────────────────────────────────────────
	srv := &http.Server{
		Addr:         fmt.Sprintf(":%s", cfg.Server.Port),
		Handler:      siteAnalytics.Middleware(router),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 45 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	// Graceful shutdown on SIGINT / SIGTERM.
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		log.Printf("🚀 ManaWise API listening on :%s", cfg.Server.Port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			ops.Error("server", "server HTTP arrestato per errore", err)
			ops.Flush()
			log.Fatalf("server error: %v", err)
		}
	}()
	ops.Started(os.Getenv("APP_VERSION"))

	<-quit
	log.Println("🛑 Shutting down...")
	stopWatch()
	ops.Stopping("arresto richiesto (SIGTERM)")
	// Stop cache janitors first.
	close(analysisCacheDone)
	close(legalityCacheDone)
	rateLimiter.Stop()
	close(sharePDFCacheDone)
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Fatalf("server shutdown error: %v", err)
	}
	log.Println("✅ Server stopped cleanly")
}

func connectMongoWithRetry(ctx context.Context, cfg config.MongoDBConfig, attempts int, baseBackoff time.Duration) (*mongodb.Client, int, int, error) {
	var lastErr error
	if attempts < 1 {
		attempts = 1
	}
	for i := 1; i <= attempts; i++ {
		client, err := mongodb.NewClient(ctx, cfg)
		if err == nil {
			return client, i, i - 1, nil
		}
		lastErr = err
		if i == attempts {
			break
		}
		backoff := time.Duration(i) * baseBackoff
		log.Printf("⚠️  MongoDB connect attempt %d/%d failed: %v | retry in %s", i, attempts, err, backoff)
		select {
		case <-ctx.Done():
			return nil, 0, i - 1, fmt.Errorf("mongodb connect aborted by context: %w", ctx.Err())
		case <-time.After(backoff):
		}
	}
	return nil, 0, attempts - 1, fmt.Errorf("mongodb connect failed after %d attempts: %w", attempts, lastErr)
}

func sanitizeMongoURI(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "<empty>"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid-uri>"
	}
	host := u.Hostname()
	if host == "" {
		return "<unknown-host>"
	}
	port := u.Port()
	if port != "" {
		return host + ":" + port
	}
	return host
}

func logConfigChecklist(cfg *config.Config) {
	if cfg == nil {
		return
	}
	env := strings.ToLower(strings.TrimSpace(cfg.Server.Environment))
	if env == "" || env == "development" || env == "dev" {
		return
	}

	if strings.TrimSpace(os.Getenv("MANAWISE_ALLOWED_ORIGINS")) == "" {
		log.Println("⚠️  MANAWISE_ALLOWED_ORIGINS not set: cross-origin requests are blocked by default in non-development environments")
	}
	if len(strings.TrimSpace(cfg.JWT.Secret)) < 32 {
		log.Println("⚠️  JWT_SECRET appears short (<32 chars): use a stronger secret in production")
	}
	if cfg.Analytics.Provider == "posthog" && strings.TrimSpace(cfg.Analytics.APIKey) == "" {
		log.Println("⚠️  ANALYTICS_PROVIDER=posthog but POSTHOG_API_KEY is empty")
	}
}
