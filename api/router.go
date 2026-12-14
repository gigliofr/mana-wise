package api

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/gigliofr/mana-wise/api/handlers"
	"github.com/gigliofr/mana-wise/api/middleware"
	"github.com/gigliofr/mana-wise/domain"
	"github.com/gigliofr/mana-wise/infrastructure/cache"
	"github.com/gigliofr/mana-wise/usecase"
	"github.com/go-chi/chi/v5"
	"github.com/gigliofr/gokit/logx"

	"github.com/gigliofr/gokit/mw"
)

// RouterDeps groups all handler dependencies.
type RouterDeps struct {
	SharedAnalysisLinkRepo domain.SharedAnalysisLinkRepository
	CardRepo               domain.CardRepository
	UserRepo               domain.UserRepository
	DeckRepo               domain.DeckRepository
	AnalyzeUC              *usecase.AnalyzeDeckUseCase
	AISuggester            *usecase.AISuggester
	EmbedBatchUC           *usecase.EmbedBatchUseCase
	ResolveCardUC          *usecase.ResolveCardByNameUseCase
	SideboardUC            *usecase.SideboardCoachUseCase
	MulliganUC             *usecase.MulliganAssistantUseCase
	MatchupUC              *usecase.MatchupSimulatorUseCase
	DeckClassifyUC         *usecase.DeckClassifierUseCase
	CommanderBracketUC     *usecase.CommanderBracketUseCase
	LegalityEvaluator      *usecase.LegalityEvaluator
	OTAUC                  *usecase.OTAUpdateUseCase
	ScoreUC                *usecase.ScoreUseCase
	ImpactScoreUC          *usecase.ImpactScoreUseCase
	Analytics              domain.AnalyticsTracker
	AnalyticsMetrics       domain.AnalyticsMetricsProvider
	PasswordResetRepo      domain.PasswordResetTokenRepository
	Mailer                 domain.EmailSender
	JWTSecret              string
	SessionTTLMinutes      int
	RefreshTTLMinutes      int
	// RateLimiter is optional; when nil the router creates its own.
	RateLimiter *middleware.RateLimiter
	// SharePDFCache is optional; when set, rendered share PDFs are cached.
	SharePDFCache *cache.Cache
}

// NewRouter builds and returns the chi router with all routes registered.
func NewRouter(deps RouterDeps) http.Handler {
	r := chi.NewRouter()
	// Global middleware must be registered before any routes.
	// Una riga JSON per richiesta (gokit/logx): request ID, percorso senza query
	// string, stato, durata e IP anonimizzato. Prima chi/middleware.Logger scriveva
	// su stdout l'URL completo (token di reset compresi) e l'IP in chiaro.
	r.Use(logx.Middleware(nil, logx.MiddlewareOptions{SkipPaths: []string{"/api/v1/health"}, TrustProxy: true}))
	r.Use(panicShieldMiddleware)
	// IP reale: CF-Connecting-IP o ultimo X-Forwarded-For (gokit). Il RealIP di chi
	// usava il primo valore di X-Forwarded-For, scelto dal client: aggirava il rate limit.
	r.Use(mw.RealIP)
	r.Use(securityHeaders)
	r.Use(corsMiddleware)

	// Rate limiter for expensive endpoints. Limits are requests per minute and
	// double as burst capacity (defaults: free 5/min, pro 50/min).
	limiter := deps.RateLimiter
	if limiter == nil {
		limiter = middleware.NewRateLimiter(10 * time.Minute)
	}
	freePerMin := envInt("RATE_LIMIT_FREE_PER_MIN", 5)
	proPerMin := envInt("RATE_LIMIT_PRO_PER_MIN", 50)
	rateLimitMW := middleware.RateLimitMiddleware(limiter, func(plan string) int {
		if plan == string(domain.PlanPro) {
			return proPerMin
		}
		return freePerMin
	})

	// Context deadline for expensive operations (30 second timeout).
	contextDeadlineMW := middleware.ContextDeadlineMiddleware(30 * time.Second)

	publicShareH := handlers.NewPublicShareHandler(deps.SharedAnalysisLinkRepo, deps.DeckRepo, deps.AnalyzeUC)
	publicSharePDFH := handlers.NewPublicSharePDFHandler(deps.SharedAnalysisLinkRepo, deps.DeckRepo, deps.AnalyzeUC).WithPDFCache(deps.SharePDFCache)
	shareAnalysisH := handlers.NewShareAnalysisHandler(deps.SharedAnalysisLinkRepo, deps.Mailer)

	// Instantiate handlers.
	authH := handlers.NewAuthHandler(deps.UserRepo, deps.JWTSecret, deps.SessionTTLMinutes, deps.RefreshTTLMinutes).
		WithPasswordResetRepo(deps.PasswordResetRepo).
		WithMailer(deps.Mailer)
	analyzeH := handlers.NewAnalyzeHandler(deps.AnalyzeUC, deps.AISuggester, deps.CommanderBracketUC, deps.UserRepo, deps.Analytics).WithLegalityEvaluator(deps.LegalityEvaluator)
	cardsH := handlers.NewCardsHandler(deps.CardRepo, deps.ResolveCardUC)
	sideboardH := handlers.NewSideboardCoachHandler(deps.SideboardUC)
	mulliganH := handlers.NewMulliganHandler(deps.MulliganUC)
	matchupH := handlers.NewMatchupHandler(deps.MatchupUC)
	deckClassifyH := handlers.NewDeckClassifyHandler(deps.DeckClassifyUC)
	embedH := handlers.NewEmbedBatchHandler(deps.EmbedBatchUC)
	otaH := handlers.NewOTAHandler(deps.OTAUC)
	analyticsH := handlers.NewAnalyticsHandler(deps.Analytics)
	var bracketStore handlers.CommanderBracketStore
	if deps.CommanderBracketUC != nil {
		bracketStore = deps.CommanderBracketUC
	}
	adminH := handlers.NewAdminHandler(deps.UserRepo, deps.AnalyticsMetrics, bracketStore)
	scoreH := handlers.NewScoreHandler(deps.AnalyzeUC, deps.ScoreUC, deps.ImpactScoreUC, deps.CommanderBracketUC, deps.UserRepo)
	metaH := handlers.NewMetaHandler()
	notificationH := handlers.NewNotificationHandler(deps.DeckRepo, deps.CardRepo)
	var deckH *handlers.DeckHandler
	var deckImportExportH *handlers.DeckImportExportHandler
	if deps.DeckRepo != nil {
		deckH = handlers.NewDeckHandler(deps.DeckRepo, deps.UserRepo, deps.CardRepo, deps.AnalyzeUC, deps.DeckClassifyUC, deps.MulliganUC).WithTracker(deps.Analytics).WithScoreUC(deps.ScoreUC).WithCommanderBracketUC(deps.CommanderBracketUC).WithLegalityEvaluator(deps.LegalityEvaluator)
		deckImportExportH = handlers.NewDeckImportExportHandler(deps.DeckRepo, deps.UserRepo, deps.CardRepo, deps.ResolveCardUC)
	}

	jwtMW := middleware.JWTAuth(deps.JWTSecret)
	freemiumMW := middleware.FreemiumGate(deps.UserRepo, deps.Analytics)
	// 10 requests per minute per IP on auth endpoints (brute-force protection).
	authRateMW := middleware.AuthRateLimit(time.Minute, 10)

	r.Route("/api/v1", func(r chi.Router) {
		// Endpoint per la condivisione analisi
		r.Post("/analysis/share", shareAnalysisH.ServeHTTP)
		r.Get("/analysis/share/{token}", publicShareH.ServeHTTP)
		r.Get("/analysis/share/{token}/pdf", publicSharePDFH.ServeHTTP)
		// Public endpoints.
		r.Get("/health", handlers.Health)
		r.Get("/meta/{format}", metaH.Snapshot)
		r.Post("/webhooks/scryfall", notificationH.IngestScryfallWebhook)

		// Auth endpoints — rate-limited per IP.
		r.Route("/auth", func(r chi.Router) {
			r.With(authRateMW).Post("/register", authH.Register)
			r.With(authRateMW).Get("/verify-email", authH.VerifyEmail)
			r.With(authRateMW).Post("/verify-email", authH.VerifyEmail)
			r.With(authRateMW).Post("/login", authH.Login)
			r.With(authRateMW).Post("/forgot-password", authH.ForgotPassword)
			r.With(authRateMW).Post("/reset-password", authH.ResetPassword)
			r.With(authRateMW).Post("/refresh", authH.Refresh)
			r.With(authRateMW).Post("/logout", authH.Logout)
			r.With(jwtMW).Get("/me", authH.Me)
			r.With(jwtMW).Post("/plan", authH.UpdatePlan)
		})

		// Protected endpoints.
		r.Group(func(r chi.Router) {
			r.Use(jwtMW)

			// Analyze/score: rate limit first, so a rejected request never consumes the
			// daily freemium quota; then the freemium gate and the context deadline.
			r.With(rateLimitMW, freemiumMW, contextDeadlineMW).Post("/analyze", analyzeH.ServeHTTP)
			r.With(rateLimitMW, freemiumMW, contextDeadlineMW).Post("/score", scoreH.Score)
			r.Get("/users/me/notifications", notificationH.Feed)
			r.Post("/sideboard/plan", sideboardH.ServeHTTP)
			r.Post("/mulligan/simulate", mulliganH.ServeHTTP)
			r.Post("/matchup/simulate", matchupH.ServeHTTP)
			r.Post("/deck/classify", deckClassifyH.ServeHTTP)

			// Cards.
			r.Get("/cards/search", cardsH.SearchByName)
			r.Post("/cards/metadata/batch", cardsH.MetadataBatch)
			r.Get("/cards/by-name/price-trend", cardsH.PriceTrendByName)
			r.Get("/cards/by-name/synergies", cardsH.SynergiesByName)
			r.Get("/cards/{id}", cardsH.GetCard)
			r.Get("/cards/{id}/price-trend", cardsH.PriceTrend)
			r.Get("/cards/{id}/synergies", cardsH.GetSynergies)

			// Saved decks — only registered when DeckRepo is wired.
			if deckH != nil {
				r.Get("/users/me/collection/gaps/{deck_id}", deckH.CollectionGaps)
				r.Post("/decks/import", deckImportExportH.Import)
				r.Get("/decks", deckH.List)
				r.Post("/decks", deckH.Create)
				r.Get("/decks/{id}", deckH.Get)
				r.Get("/decks/{id}/summary", deckH.Summary)
				r.Get("/decks/{id}/price", deckH.Price)
				r.Get("/decks/{id}/budget", deckH.Budget)
				r.Get("/decks/{id}/analysis", deckH.Analysis)
				r.Get("/decks/{id}/synergies", deckH.Synergies)
				r.Post("/decks/{id}/sideboard/suggest", deckH.SideboardSuggest)
				r.Post("/decks/{id}/simulate", deckH.Simulate)
				r.Get("/decks/{id}/history", deckH.History)
				r.Post("/decks/{id}/restore/{version}", deckH.Restore)
				r.Get("/decks/{id}/legality", deckH.Legality)
				r.Get("/decks/{id}/export", deckImportExportH.Export)
				r.Put("/decks/{id}", deckH.Update)
				r.Delete("/decks/{id}", deckH.Delete)
			}

			// Embeddings pipeline.
			r.Post("/embed/batch", embedH.ServeHTTP)

			// Analytics.
			r.Post("/analytics/upgrade-click", analyticsH.UpgradeClick)

			// OTA routes can be disabled in non-firmware deployments.
			if otaEnabledFromEnv() {
				// Pubblicare un firmware lo distribuisce ai dispositivi: serve anche
				// il segreto admin (X-Admin-Secret), non basta un account registrato.
				r.With(authRateMW, handlers.AdminSecretMiddleware).Post("/ota/release", otaH.PublishRelease)
				r.Post("/ota/report-boot", otaH.ReportBoot)
				r.Get("/ota/manifest", otaH.Manifest)
			}
		})

		// Admin endpoints — protected by ADMIN_SECRET header.
		r.Route("/admin", func(r chi.Router) {
			r.Use(authRateMW) // brute-force protection on the admin secret
			r.Use(handlers.AdminSecretMiddleware)
			r.Post("/user/plan", adminH.UpdateUserPlan)
			r.Get("/metrics/funnel", adminH.FunnelMetrics)
			r.Get("/metrics/stability", adminH.StabilityMetrics)
			r.Get("/commander-brackets", adminH.CommanderBrackets)
			r.Put("/commander-brackets", adminH.UpdateCommanderBrackets)
		})
	})

	// SPA / frontend fallback.
	// Serve static assets directly, and fallback to index.html for client routes
	// (e.g. /login) so deep links in the React app don't return 404.
	r.Handle("/*", spaFallbackHandler("./web/dist"))

	return r
}

// PanicHook, se impostato, riceve i panic recuperati dagli handler
// (es. notifyx.Ops.PanicHook() per l'avviso su Telegram).
var PanicHook mw.PanicHook

func panicShieldMiddleware(next http.Handler) http.Handler {
	if next == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			safeWriteInternalError(w)
		})
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		safeServeHTTP(next, w, r, "panicShieldMiddleware")
	})
}

func safeServeHTTP(next http.Handler, w http.ResponseWriter, r *http.Request, scope string) {
	defer func() {
		if rec := recover(); rec != nil {
			if scope == "" {
				scope = "unknown"
			}
			reqID := logx.RequestID(r.Context())
			if reqID != "" {
				log.Printf("panic in %s req_id=%s: %v\n%s", scope, reqID, rec, debug.Stack())
			} else {
				log.Printf("panic in %s: %v\n%s", scope, rec, debug.Stack())
			}
			if PanicHook != nil {
				PanicHook(r, rec, debug.Stack())
			}
			safeWriteInternalError(w)
		}
	}()

	if next == nil {
		safeWriteInternalError(w)
		return
	}
	if r == nil || r.URL == nil || r.Header == nil {
		safeWriteInternalError(w)
		return
	}

	next.ServeHTTP(w, r)
}

func safeWriteInternalError(w http.ResponseWriter) {
	defer func() {
		_ = recover()
	}()
	if w == nil {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write([]byte(`{"error":"internal server error"}`))
}

func spaFallbackHandler(distDir string) http.Handler {
	fileServer := http.FileServer(http.Dir(distDir))
	indexFile := filepath.Join(distDir, "index.html")
	serveIndex := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		http.ServeFile(w, r, indexFile)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				reqID := logx.RequestID(r.Context())
				if reqID != "" {
					log.Printf("panic in spaFallbackHandler req_id=%s: %v\n%s", reqID, rec, debug.Stack())
				} else {
					log.Printf("panic in spaFallbackHandler: %v\n%s", rec, debug.Stack())
				}
				safeWriteInternalError(w)
			}
		}()

		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}

		cleanPath := filepath.Clean(strings.TrimPrefix(r.URL.Path, "/"))
		if cleanPath == "." || cleanPath == string(filepath.Separator) {
			serveIndex(w, r)
			return
		}

		candidate := filepath.Join(distDir, cleanPath)
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			fileServer.ServeHTTP(w, r)
			return
		}

		if filepath.Ext(cleanPath) != "" {
			w.Header().Set("Cache-Control", "no-store")
			http.NotFound(w, r)
			return
		}

		serveIndex(w, r)
	})
}

// corsMiddleware sets permissive CORS headers for development.
// In production, restrict AllowedOrigins to the actual domain.
func corsMiddleware(next http.Handler) http.Handler {
	if next == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		})
	}

	allowedOrigins := allowedOriginsFromEnv()
	allowAny := len(allowedOrigins) == 1 && allowedOrigins[0] == "*"
	allowedSet := map[string]bool{}
	for _, origin := range allowedOrigins {
		allowedSet[origin] = true
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r == nil || r.URL == nil || r.Header == nil {
			safeWriteInternalError(w)
			return
		}

		origin := strings.TrimSpace(r.Header.Get("Origin"))
		allowOrigin := ""
		if allowAny {
			allowOrigin = "*"
		} else if origin != "" && allowedSet[origin] {
			allowOrigin = origin
		}

		if allowOrigin != "" {
			w.Header().Set("Access-Control-Allow-Origin", allowOrigin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Vary", "Origin")
		}

		if r.Method == http.MethodOptions {
			if origin != "" && allowOrigin == "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"origin not allowed"}`))
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		safeServeHTTP(next, w, r, "corsMiddleware")
	})
}

func allowedOriginsFromEnv() []string {
	raw := strings.TrimSpace(os.Getenv("MANAWISE_ALLOWED_ORIGINS"))
	if raw == "" {
		env := strings.ToLower(strings.TrimSpace(os.Getenv("ENVIRONMENT")))
		if env == "" || env == "development" || env == "dev" {
			return []string{"*"}
		}
		// Production-safe default: no cross-origin access unless explicitly allowlisted.
		return []string{}
	}

	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		origin := strings.TrimSpace(p)
		if origin == "" {
			continue
		}
		if origin == "*" {
			return []string{"*"}
		}
		out = append(out, origin)
	}
	return out
}

func otaEnabledFromEnv() bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("OTA_ENABLED")))
	if raw == "" {
		// OTA firmware routes are unrelated to deck analysis: off unless enabled.
		return false
	}
	return raw == "1" || raw == "true" || raw == "yes" || raw == "on"
}

// envInt reads a positive integer from the environment, falling back to def.
func envInt(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return def
	}
	return n
}
