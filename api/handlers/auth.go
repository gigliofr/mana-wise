package handlers

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/gigliofr/gokit/authx/session"
	"github.com/google/uuid"
	"github.com/gigliofr/mana-wise/api/middleware"
	"github.com/gigliofr/mana-wise/domain"
	"github.com/gigliofr/mana-wise/infrastructure/notifications"
	"golang.org/x/crypto/bcrypt"
)

// AuthHandler handles user registration and login.
type AuthHandler struct {
	userRepo      domain.UserRepository
	resetTokenRepo domain.PasswordResetTokenRepository
	mailer        domain.EmailSender
	jwtSecret     string
	sessionTTLMinutes int
	refreshTTLMinutes int
}

// NewAuthHandler creates an AuthHandler.
func NewAuthHandler(userRepo domain.UserRepository, jwtSecret string, sessionTTLMinutes int, refreshTTLMinutes ...int) *AuthHandler {
	refreshTTL := 7 * 24 * 60
	if len(refreshTTLMinutes) > 0 && refreshTTLMinutes[0] > 0 {
		refreshTTL = refreshTTLMinutes[0]
	}
	return &AuthHandler{
		userRepo:    userRepo,
		mailer:      domain.NoopEmailSender{},
		jwtSecret:   jwtSecret,
		sessionTTLMinutes: sessionTTLMinutes,
		refreshTTLMinutes: refreshTTL,
	}
}

// WithPasswordResetRepo enables forgot/reset-password token persistence.
func (h *AuthHandler) WithPasswordResetRepo(repo domain.PasswordResetTokenRepository) *AuthHandler {
	h.resetTokenRepo = repo
	return h
}

// WithMailer enables transactional auth emails.
func (h *AuthHandler) WithMailer(mailer domain.EmailSender) *AuthHandler {
	if mailer != nil {
		h.mailer = mailer
	}
	return h
}

// RegisterRequest is the JSON body for POST /auth/register.
type RegisterRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Name     string `json:"name"`
}

// UpdatePlanRequest is the JSON body for POST /auth/plan.
type UpdatePlanRequest struct {
	Plan              string `json:"plan"`
	DonationTier      string `json:"donation_tier,omitempty"`
	DonationReference string `json:"donation_reference,omitempty"`
}

// LoginRequest is the JSON body for POST /auth/login.
type LoginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// ForgotPasswordRequest is the JSON body for POST /auth/forgot-password.
type ForgotPasswordRequest struct {
	Email string `json:"email"`
}

// ResetPasswordRequest is the JSON body for POST /auth/reset-password.
type ResetPasswordRequest struct {
	Token       string `json:"token"`
	NewPassword string `json:"new_password"`
}

// VerifyEmailRequest is the JSON body for POST /auth/verify-email.
type VerifyEmailRequest struct {
	Token string `json:"token"`
}

// TokenResponse is returned by register and login.
type TokenResponse struct {
	Token        string       `json:"token"`
	RefreshToken string       `json:"refresh_token,omitempty"`
	User         *domain.User `json:"user"`
}

// RegisterResponse is returned by register.
type RegisterResponse struct {
	Status               string `json:"status"`
	Message              string `json:"message"`
	RequiresVerification bool   `json:"requires_verification"`
}

// RefreshRequest is the JSON body for POST /auth/refresh.
type RefreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

// Refresh handles POST /auth/refresh for authenticated users.
func (h *AuthHandler) Refresh(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserIDFromContext(r.Context())
	if userID == "" {
		refreshToken, badRequest, err := extractRefreshToken(r)
		if err != nil {
			WriteAPIErrorFromMsg(w, "invalid request body", http.StatusBadRequest)
			return
		}
		if badRequest || strings.TrimSpace(refreshToken) == "" {
			WriteAPIErrorFromMsg(w, "refresh_token is required", http.StatusBadRequest)
			return
		}

		claims, parseErr := middleware.ParseTokenClaims(refreshToken, h.jwtSecret)
		if parseErr != nil {
			WriteAPIErrorFromMsg(w, "invalid or expired token", http.StatusUnauthorized)
			return
		}
		if claims.TokenType != "" && claims.TokenType != "refresh" {
			WriteAPIErrorFromMsg(w, "invalid token type", http.StatusUnauthorized)
			return
		}

		userID = strings.TrimSpace(claims.UserID)
		if userID == "" {
			WriteAPIErrorFromMsg(w, "invalid token claims", http.StatusUnauthorized)
			return
		}
	}

	user, err := h.userRepo.FindByID(r.Context(), userID)
	if err != nil || user == nil {
		WriteAPIErrorFromMsg(w, "user not found", http.StatusNotFound)
		return
	}

	if user.Plan == domain.PlanPro && user.ProUntil != nil && !user.ProUntil.After(time.Now().UTC()) {
		user.Plan = domain.PlanFree
		user.ProUntil = nil
		_ = h.userRepo.Update(r.Context(), user)
	}

	user.Remaining = user.RemainingAnalyses(domain.CurrentBusinessDay())
	resp, err := h.issueSession(w, r, user)
	if err != nil {
		WriteAPIErrorFromMsg(w, "could not generate token", http.StatusInternalServerError)
		return
	}

	jsonOK(w, resp)
}

// Register handles POST /auth/register.
func (h *AuthHandler) Register(w http.ResponseWriter, r *http.Request) {
	var req RegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteAPIErrorFromMsg(w, "invalid request body", http.StatusBadRequest)
		return
	}

	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	req.Name = strings.TrimSpace(req.Name)

	if req.Email == "" || req.Password == "" || req.Name == "" {
		WriteAPIErrorFromMsg(w, "email, password and name are required", http.StatusBadRequest)
		return
	}
	if len(req.Password) < 8 {
		WriteAPIErrorFromMsg(w, "password must be at least 8 characters", http.StatusBadRequest)
		return
	}

	existing, err := h.userRepo.FindByEmail(r.Context(), req.Email)
	if err != nil {
		WriteAPIErrorFromMsg(w, "internal error", http.StatusInternalServerError)
		return
	}
	if existing != nil {
		WriteAPIErrorFromMsg(w, "email already registered", http.StatusConflict)
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		WriteAPIErrorFromMsg(w, "internal error", http.StatusInternalServerError)
		return
	}

	user := &domain.User{
		ID:           uuid.New().String(),
		Email:        req.Email,
		PasswordHash: string(hash),
		Name:         req.Name,
		Plan:         domain.PlanFree,
		EmailVerificationPending: true,
		CreatedAt:    time.Now().UTC(),
	}
	if err = h.userRepo.Create(r.Context(), user); err != nil {
		WriteAPIErrorFromMsg(w, "could not create user", http.StatusInternalServerError)
		return
	}

	if h.resetTokenRepo == nil {
		WriteAPIErrorFromMsg(w, "email verification is not configured", http.StatusServiceUnavailable)
		return
	}

	verificationToken, err := generateHexToken(24)
	if err != nil {
		WriteAPIErrorFromMsg(w, "could not generate verification token", http.StatusInternalServerError)
		return
	}

	verificationTTL := emailVerificationTokenTTL()
	expiresAt := time.Now().UTC().Add(verificationTTL)
	rec := &domain.PasswordResetToken{
		Token:     verificationToken,
		UserID:    user.ID,
		Email:     user.Email,
		Purpose:   "email_verification",
		ExpiresAt: expiresAt,
		CreatedAt: time.Now().UTC(),
	}
	if err := h.resetTokenRepo.Create(r.Context(), rec); err != nil {
		WriteAPIErrorFromMsg(w, "could not create verification token", http.StatusInternalServerError)
		return
	}

	verificationURL := buildEmailVerificationURL(r, verificationToken)
	
	// Generate formatted email template
	tmpl := notifications.VerifyEmailTemplate(verificationURL, expiresAt)
	_ = h.sendEmail(user.Email, tmpl.Subject, tmpl.TextBody, tmpl.HtmlBody)
	log.Printf("[auth] verify-email link generated user=%s url=%s", user.Email, redactActionURLForLog(verificationURL))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(RegisterResponse{
		Status:               "accepted",
		Message:              "account created; verify your email to continue",
		RequiresVerification: true,
	})
}

// VerifyEmail handles GET/POST /auth/verify-email.
func (h *AuthHandler) VerifyEmail(w http.ResponseWriter, r *http.Request) {
	if h.resetTokenRepo == nil {
		WriteAPIErrorFromMsg(w, "email verification is not configured", http.StatusServiceUnavailable)
		return
	}

	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" && r.Method == http.MethodPost {
		var req VerifyEmailRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			WriteAPIErrorFromMsg(w, "invalid request body", http.StatusBadRequest)
			return
		}
		token = strings.TrimSpace(req.Token)
	}

	if token == "" {
		writeEmailVerificationHTML(w, false, "Missing verification token")
		return
	}

	rec, err := h.resetTokenRepo.Consume(r.Context(), token)
	if err != nil {
		WriteAPIErrorFromMsg(w, "internal error", http.StatusInternalServerError)
		return
	}
	if rec == nil || rec.Purpose != "email_verification" {
		writeEmailVerificationHTML(w, false, "Invalid or expired verification token")
		return
	}

	user, err := h.userRepo.FindByID(r.Context(), rec.UserID)
	if err != nil {
		WriteAPIErrorFromMsg(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil {
		writeEmailVerificationHTML(w, false, "User not found")
		return
	}

	now := time.Now().UTC()
	user.EmailVerificationPending = false
	user.EmailVerifiedAt = &now
	user.UpdatedAt = now
	if err := h.userRepo.Update(r.Context(), user); err != nil {
		WriteAPIErrorFromMsg(w, "could not verify account", http.StatusInternalServerError)
		return
	}

	writeEmailVerificationHTML(w, true, "Email verified successfully. You can now sign in.")
}

// ForgotPassword handles POST /auth/forgot-password.
func (h *AuthHandler) ForgotPassword(w http.ResponseWriter, r *http.Request) {
	var req ForgotPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteAPIErrorFromMsg(w, "invalid request body", http.StatusBadRequest)
		return
	}

	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email == "" {
		WriteAPIErrorFromMsg(w, "email is required", http.StatusBadRequest)
		return
	}

	if h.resetTokenRepo == nil {
		jsonOK(w, map[string]any{"status": "accepted", "message": "if the email exists, reset instructions will be sent"})
		return
	}

	user, err := h.userRepo.FindByEmail(r.Context(), email)
	if err != nil {
		WriteAPIErrorFromMsg(w, "internal error", http.StatusInternalServerError)
		return
	}

	if user != nil {
		token, err := generateHexToken(24)
		if err == nil {
			ttl := passwordResetTokenTTL()
			expiresAt := time.Now().UTC().Add(ttl)
			rec := &domain.PasswordResetToken{
				Token:     token,
				UserID:    user.ID,
				Email:     user.Email,
				Purpose:   "password_reset",
				ExpiresAt: expiresAt,
				CreatedAt: time.Now().UTC(),
			}
			if err := h.resetTokenRepo.Create(r.Context(), rec); err == nil {
				resetURL := buildActionURL(strings.TrimSpace(os.Getenv("FRONTEND_RESET_PASSWORD_URL")), "/reset-password", token)
				log.Printf("[auth] reset-password link generated user=%s url=%s", user.Email, redactActionURLForLog(resetURL))
				
				// Generate formatted email template
				tmpl := notifications.ResetPasswordTemplate(resetURL, expiresAt)
				_ = h.sendEmail(user.Email, tmpl.Subject, tmpl.TextBody, tmpl.HtmlBody)
			}
		}
	}

	jsonOK(w, map[string]any{"status": "accepted", "message": "if the email exists, reset instructions will be sent"})
}

// ResetPassword handles POST /auth/reset-password.
func (h *AuthHandler) ResetPassword(w http.ResponseWriter, r *http.Request) {
	var req ResetPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteAPIErrorFromMsg(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if len(strings.TrimSpace(req.NewPassword)) < 8 {
		WriteAPIErrorFromMsg(w, "password must be at least 8 characters", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Token) == "" {
		WriteAPIErrorFromMsg(w, "token is required", http.StatusBadRequest)
		return
	}
	if h.resetTokenRepo == nil {
		WriteAPIErrorFromMsg(w, "password reset is not configured", http.StatusServiceUnavailable)
		return
	}

	rec, err := h.resetTokenRepo.Consume(r.Context(), strings.TrimSpace(req.Token))
	if err != nil {
		WriteAPIErrorFromMsg(w, "internal error", http.StatusInternalServerError)
		return
	}
	if rec == nil || rec.Purpose != "password_reset" {
		WriteAPIErrorFromMsg(w, "invalid or expired token", http.StatusUnauthorized)
		return
	}

	user, err := h.userRepo.FindByID(r.Context(), rec.UserID)
	if err != nil {
		WriteAPIErrorFromMsg(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil {
		WriteAPIErrorFromMsg(w, "user not found", http.StatusNotFound)
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(strings.TrimSpace(req.NewPassword)), bcrypt.DefaultCost)
	if err != nil {
		WriteAPIErrorFromMsg(w, "internal error", http.StatusInternalServerError)
		return
	}
	user.PasswordHash = string(hash)
	user.UpdatedAt = time.Now().UTC()
	if err := h.userRepo.Update(r.Context(), user); err != nil {
		WriteAPIErrorFromMsg(w, "could not update password", http.StatusInternalServerError)
		return
	}

	confirmText := "Your ManaWise password has been changed successfully."
	confirmHTML := "<p>Your ManaWise password has been changed successfully.</p>"
	_ = h.sendEmail(user.Email, "ManaWise password changed", confirmText, confirmHTML)

	jsonOK(w, map[string]any{"status": "ok"})
}

// Login handles POST /auth/login.
func (h *AuthHandler) Login(w http.ResponseWriter, r *http.Request) {
	var req LoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteAPIErrorFromMsg(w, "invalid request body", http.StatusBadRequest)
		return
	}

	req.Email = strings.ToLower(strings.TrimSpace(req.Email))

	user, err := h.userRepo.FindByEmail(r.Context(), req.Email)
	if err != nil {
		WriteAPIErrorFromMsg(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil {
		WriteAPIErrorFromMsg(w, "invalid credentials", http.StatusUnauthorized)
		return
	}

	if err = bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(req.Password)); err != nil {
		WriteAPIErrorFromMsg(w, "invalid credentials", http.StatusUnauthorized)
		return
	}

	if user.EmailVerificationPending {
		WriteAPIErrorFromMsg(w, "email not verified; please verify your email first", http.StatusForbidden)
		return
	}

	if user.Plan == domain.PlanPro && user.ProUntil != nil && !user.ProUntil.After(time.Now().UTC()) {
		user.Plan = domain.PlanFree
		user.ProUntil = nil
		_ = h.userRepo.Update(r.Context(), user)
	}

	resp, err := h.issueSession(w, r, user)
	if err != nil {
		WriteAPIErrorFromMsg(w, "could not generate token", http.StatusInternalServerError)
		return
	}
	user.Remaining = user.RemainingAnalyses(domain.CurrentBusinessDay())

	jsonOK(w, resp)
}

// UpdatePlan handles POST /auth/plan for authenticated users.
func (h *AuthHandler) UpdatePlan(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserIDFromContext(r.Context())
	if userID == "" {
		WriteAPIErrorFromMsg(w, "unauthenticated", http.StatusUnauthorized)
		return
	}

	var req UpdatePlanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteAPIErrorFromMsg(w, "invalid request body", http.StatusBadRequest)
		return
	}

	plan := domain.Plan(strings.ToLower(strings.TrimSpace(req.Plan)))
	switch plan {
	case domain.PlanFree, domain.PlanPro:
	default:
		WriteAPIErrorFromMsg(w, "invalid plan: supported values are free, pro", http.StatusBadRequest)
		return
	}

	user, err := h.userRepo.FindByID(r.Context(), userID)
	if err != nil || user == nil {
		WriteAPIErrorFromMsg(w, "user not found", http.StatusNotFound)
		return
	}

	// Pro can only be granted by an admin (POST /admin/user/plan) or, later, by
	// a verified payment webhook. Self-service activation used to accept any
	// donation_reference without verification and could be repeated to extend
	// pro_until indefinitely.
	if plan == domain.PlanPro {
		if user.HasActivePro() {
			user.Remaining = user.RemainingAnalyses(domain.CurrentBusinessDay())
			resp, err := h.issueSession(w, r, user)
			if err != nil {
				WriteAPIErrorFromMsg(w, "could not generate token", http.StatusInternalServerError)
				return
			}
			jsonOK(w, resp)
			return
		}
		WriteAPIError(w, domain.NewAPIError(
			"pro activation requires a verified payment: contact support to activate your plan",
			domain.ErrPaymentRequired,
		), http.StatusPaymentRequired)
		return
	}

	// Downgrade to free.
	if user.Plan != plan {
		if user.Plan == domain.PlanPro && user.ProUntil != nil && user.ProUntil.After(time.Now().UTC()) {
			WriteAPIErrorFromMsg(w, fmt.Sprintf("active pro entitlement until %s", user.ProUntil.UTC().Format(time.RFC3339)), http.StatusConflict)
			return
		}
		user.Plan = domain.PlanFree
		user.ProUntil = nil
		user.UpdatedAt = time.Now().UTC()
	}

	if err := h.userRepo.Update(r.Context(), user); err != nil {
		WriteAPIErrorFromMsg(w, "could not update plan", http.StatusInternalServerError)
		return
	}

	user.Remaining = user.RemainingAnalyses(domain.CurrentBusinessDay())
	resp, err := h.issueSession(w, r, user)
	if err != nil {
		WriteAPIErrorFromMsg(w, "could not generate token", http.StatusInternalServerError)
		return
	}

	jsonOK(w, resp)
}

// Me handles GET /auth/me.
func (h *AuthHandler) Me(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserIDFromContext(r.Context())
	user, err := h.userRepo.FindByID(r.Context(), userID)
	if err != nil || user == nil {
		WriteAPIErrorFromMsg(w, "user not found", http.StatusNotFound)
		return
	}
	if user.Plan == domain.PlanPro && user.ProUntil != nil && !user.ProUntil.After(time.Now().UTC()) {
		user.Plan = domain.PlanFree
		user.ProUntil = nil
		_ = h.userRepo.Update(r.Context(), user)
	}
	user.Remaining = user.RemainingAnalyses(domain.CurrentBusinessDay())
	jsonOK(w, user)
}

func (h *AuthHandler) sendEmail(to, subject, textBody, htmlBody string) error {
	if h.mailer == nil {
		return nil
	}
	return h.mailer.Send(to, subject, textBody, htmlBody)
}

func (h *AuthHandler) issueTokens(user *domain.User) (TokenResponse, error) {
	if user == nil {
		return TokenResponse{}, fmt.Errorf("user is nil")
	}

	accessToken, err := middleware.GenerateToken(user.ID, user.Email, string(user.Plan), h.jwtSecret, h.sessionTTLMinutes)
	if err != nil {
		return TokenResponse{}, err
	}

	refreshToken, err := middleware.GenerateRefreshToken(user.ID, user.Email, string(user.Plan), h.jwtSecret, h.refreshTTLMinutes)
	if err != nil {
		return TokenResponse{}, err
	}

	return TokenResponse{Token: accessToken, RefreshToken: refreshToken, User: user}, nil
}

// refreshCookiePath limita l'invio del cookie del refresh token alle sole rotte di autenticazione.
const refreshCookiePath = "/api/v1/auth"

// refreshCookie restituisce il cookie HttpOnly del refresh token; Secure se la
// richiesta arriva in HTTPS (direttamente o dietro proxy).
func refreshCookie(r *http.Request) session.RefreshCookie {
	return session.RefreshCookie{Path: refreshCookiePath, Secure: isHTTPSRequest(r)}
}

func isHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(firstHeaderValue(r.Header.Get("X-Forwarded-Proto")), "https")
}

// issueSession emette la coppia di token: il refresh token va solo nel cookie
// HttpOnly (JavaScript non può leggerlo), l'access token nella risposta JSON.
func (h *AuthHandler) issueSession(w http.ResponseWriter, r *http.Request, user *domain.User) (TokenResponse, error) {
	resp, err := h.issueTokens(user)
	if err != nil {
		return resp, err
	}
	refreshCookie(r).Set(w, resp.RefreshToken, time.Duration(h.refreshTTLMinutes)*time.Minute)
	resp.RefreshToken = ""
	return resp, nil
}

// Logout handles POST /auth/logout: cancella il cookie del refresh token.
func (h *AuthHandler) Logout(w http.ResponseWriter, r *http.Request) {
	refreshCookie(r).Clear(w)
	jsonOK(w, map[string]any{"status": "ok"})
}

// extractRefreshToken legge il refresh token dal cookie HttpOnly; per i client
// che lo tengono ancora in localStorage (versioni precedenti) accetta anche
// l'intestazione Authorization o il corpo JSON, e la risposta li porta sul cookie.
func extractRefreshToken(r *http.Request) (token string, badRequest bool, err error) {
	if r == nil {
		return "", true, nil
	}
	if c := refreshCookie(r).Get(r); strings.TrimSpace(c) != "" {
		return strings.TrimSpace(c), false, nil
	}

	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if authHeader != "" {
		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
			return "", true, nil
		}
		if strings.TrimSpace(parts[1]) == "" {
			return "", true, nil
		}
		return strings.TrimSpace(parts[1]), false, nil
	}

	if r.Body == nil {
		return "", false, nil
	}

	body, readErr := io.ReadAll(r.Body)
	if readErr != nil {
		return "", false, readErr
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return "", false, nil
	}

	var req RefreshRequest
	if decodeErr := json.Unmarshal(body, &req); decodeErr != nil {
		return "", false, decodeErr
	}
	return strings.TrimSpace(req.RefreshToken), false, nil
}

func generateHexToken(size int) (string, error) {
	if size <= 0 {
		size = 24
	}
	raw := make([]byte, size)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func passwordResetTokenTTL() time.Duration {
	raw := strings.TrimSpace(os.Getenv("PASSWORD_RESET_TOKEN_TTL_MINUTES"))
	if raw == "" {
		return 30 * time.Minute
	}
	v, err := time.ParseDuration(raw + "m")
	if err != nil || v <= 0 {
		return 30 * time.Minute
	}
	return v
}

func emailVerificationTokenTTL() time.Duration {
	raw := strings.TrimSpace(os.Getenv("EMAIL_VERIFICATION_TOKEN_TTL_MINUTES"))
	if raw == "" {
		return 24 * time.Hour
	}
	v, err := time.ParseDuration(raw + "m")
	if err != nil || v <= 0 {
		return 24 * time.Hour
	}
	return v
}

func buildEmailVerificationURL(r *http.Request, token string) string {
	base := strings.TrimSpace(os.Getenv("MANAWISE_PUBLIC_BASE_URL"))
	if base == "" {
		scheme := "https"
		if r != nil {
			if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
				scheme = proto
			} else if r.TLS == nil && strings.Contains(strings.ToLower(strings.TrimSpace(r.Host)), "localhost") {
				scheme = "http"
			}
			host := strings.TrimSpace(r.Host)
			if host != "" {
				base = scheme + "://" + host
			}
		}
	}
	if base == "" {
		base = "https://mana-wise.geniuscrafters.it"
	}

	base = strings.TrimRight(base, "/")
	return base + "/api/v1/auth/verify-email?token=" + url.QueryEscape(strings.TrimSpace(token))
}

func writeEmailVerificationHTML(w http.ResponseWriter, success bool, message string) {
	if w == nil {
		return
	}

	status := http.StatusOK
	title := "Email verification completed"
	if !success {
		status = http.StatusUnauthorized
		title = "Email verification failed"
	}

	// Pagina statica con stile inline: CSP propria, senza script.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'self'; base-uri 'none'; form-action 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte("<!doctype html><html><head><meta charset=\"utf-8\"><title>ManaWise</title></head><body style=\"font-family:Arial,sans-serif;padding:24px\"><h2>" + html.EscapeString(title) + "</h2><p>" + html.EscapeString(message) + "</p></body></html>"))
}

func buildActionURL(base, defaultPath, token string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}

	base = strings.TrimSpace(base)
	if base == "" {
		base = strings.TrimSpace(defaultPath)
	}
	if base == "" {
		base = "/reset-password"
	}

	if u, err := url.Parse(base); err == nil {
		q := u.Query()
		for key := range q {
			cleanKey := strings.ToLower(strings.TrimSpace(key))
			if strings.Contains(cleanKey, "token") {
				q.Del(key)
			}
		}
		q.Set("token", token)
		u.RawQuery = q.Encode()
		return u.String()
	}

	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	if strings.HasSuffix(base, "?") || strings.HasSuffix(base, "&") {
		sep = ""
	}
	return base + sep + "token=" + url.QueryEscape(token)
}

func redactTokenForLog(token string) string {
	clean := strings.TrimSpace(token)
	if clean == "" {
		return ""
	}
	if len(clean) <= 8 {
		return "***"
	}
	return clean[:4] + "..." + clean[len(clean)-4:]
}

func redactActionURLForLog(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}

	q := u.Query()
	for key := range q {
		if strings.Contains(strings.ToLower(strings.TrimSpace(key)), "token") {
			vals := q[key]
			for i := range vals {
				vals[i] = redactTokenForLog(vals[i])
			}
			q[key] = vals
		}
	}
	u.RawQuery = q.Encode()

	for _, prefix := range []string{"/verify-email/", "/reset-password/"} {
		pathLower := strings.ToLower(u.Path)
		idx := strings.Index(pathLower, prefix)
		if idx < 0 {
			continue
		}
		start := idx + len(prefix)
		if start >= len(u.Path) {
			continue
		}
		tail := u.Path[start:]
		sepIdx := strings.IndexByte(tail, '/')
		tokenPart := tail
		rest := ""
		if sepIdx >= 0 {
			tokenPart = tail[:sepIdx]
			rest = tail[sepIdx:]
		}
		u.Path = u.Path[:start] + redactTokenForLog(tokenPart) + rest
		break
	}

	return u.String()
}

// Health handles GET /api/v1/health.
func Health(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	resp := map[string]string{
		"status": "ok",
		"time":   time.Now().UTC().Format(time.RFC3339),
	}
	if version := strings.TrimSpace(os.Getenv("MANAWISE_VERSION")); version != "" {
		resp["version"] = version
	} else if version := strings.TrimSpace(os.Getenv("RAILWAY_GIT_COMMIT_SHA")); version != "" {
		resp["version"] = version
	} else if version := strings.TrimSpace(os.Getenv("GIT_SHA")); version != "" {
		resp["version"] = version
	}
	_ = json.NewEncoder(w).Encode(resp)
}
