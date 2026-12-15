package marketing

import (
	"context"
	"errors"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ai-workspace-services/marketing-email-service/internal/auth"
)

// Server wires HTTP dependencies for marketing-email-service.
type Server struct {
	Service     *Service
	Verifier    *auth.Verifier
	Middlewares []gin.HandlerFunc
}

// NewRouter constructs a Gin engine with logging, recovery, health, self-service, admin, and internal routes.
func NewRouter(s Server) *gin.Engine {
	r := gin.New()
	if len(s.Middlewares) > 0 {
		r.Use(s.Middlewares...)
	}
	r.Use(gin.LoggerWithConfig(gin.LoggerConfig{
		SkipPaths: []string{"/healthz", "/readyz", "/api/health"},
	}))
	r.Use(gin.Recovery())
	RegisterRoutes(r, s)
	return r
}

// RegisterRoutes mounts all marketing-email-service HTTP endpoints onto r.
func RegisterRoutes(r *gin.Engine, s Server) {
	r.GET("/healthz", s.healthz)
	r.GET("/readyz", s.readyz)
	r.GET("/api/health", s.healthz)
	r.GET("/api/ping", s.ping)

	authGroup := r.Group("/api/auth")
	// Self-service endpoints accept a scoped opaque capability token (?key=...) OR a user session JWT.
	authGroup.GET("/email-preferences", emailPreferencePrivacy, s.getEmailPreferences)
	authGroup.PUT("/email-preferences", emailPreferencePrivacy, s.putEmailPreferences)
	authGroup.POST("/email-unsubscribe", emailPreferencePrivacy, s.unsubscribeEmail)

	if s.Verifier != nil {
		admin := authGroup.Group("/admin")
		admin.Use(s.Verifier.AuthMiddleware())
		admin.GET("/email-campaigns", s.listEmailCampaigns)
		admin.POST("/email-campaigns", s.createEmailCampaign)
		admin.PUT("/email-campaigns/:campaignId", s.updateEmailCampaign)
		admin.POST("/email-campaigns/:campaignId/preview", s.previewEmailCampaign)
		admin.POST("/email-campaigns/:campaignId/launch", s.launchEmailCampaign)
		admin.POST("/email-campaigns/:campaignId/cancel", s.cancelEmailCampaign)
		admin.GET("/email-campaigns/:campaignId/deliveries", s.emailCampaignDeliveries)
		admin.POST("/email-deliveries/:deliveryId/retry", s.retryEmailDelivery)
		admin.POST("/email-deliveries/:deliveryId/confirm-accepted", s.confirmEmailAcceptance)
		admin.POST("/email-dispatch", s.dispatchEmails)
		admin.GET("/email-onboarding", s.getEmailOnboarding)
		admin.PUT("/email-onboarding/:stepId", s.putEmailOnboarding)
		admin.POST("/email-onboarding/:stepId/test-send", s.testSendEmailOnboarding)
		admin.POST("/email-onboarding-batch/preview", s.previewEmailOnboardingBatch)
		admin.POST("/email-onboarding-batch/send", s.sendEmailOnboardingBatch)
		admin.GET("/email-suppressions", s.manageEmailSuppressions)
		admin.PUT("/email-suppressions", s.manageEmailSuppressions)
		admin.GET("/email-management", emailPreferencePrivacy, s.getEmailManagement)
		admin.PUT("/email-management", emailPreferencePrivacy, s.putEmailManagement)
		admin.POST("/email-management/preview", emailPreferencePrivacy, s.previewMarketingFooter)

		internal := r.Group("/api/internal/marketing-email")
		internal.Use(s.Verifier.InternalAuthMiddleware())
		internal.POST("/onboarding/enroll", s.internalEnrollOnboarding)
		internal.POST("/dispatch", s.internalDispatchEmails)
	}
}

func (s Server) healthz(c *gin.Context) {
	senderReady := s.Service != nil && s.Service.SenderConfigured()
	workerEnabled := s.Service != nil && s.Service.WorkerEnabled()
	c.JSON(http.StatusOK, gin.H{
		"status":        "ok",
		"service":       "marketing-email-service",
		"senderReady":   senderReady,
		"workerEnabled": workerEnabled,
	})
}

func (s Server) readyz(c *gin.Context) {
	if s.Service == nil || s.Service.Store() == nil || s.Service.Store().DB() == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "not_ready", "database": "not_configured"})
		return
	}
	probeCtx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	if err := s.Service.Store().Ping(probeCtx); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "not_ready", "database": "unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"status":   "ready",
		"database": "ok",
		"service":  "marketing-email-service",
	})
}

func (s Server) ping(c *gin.Context) {
	version := "dev"
	if s.Service != nil && s.Service.version != "" {
		version = s.Service.version
	}
	c.JSON(http.StatusOK, gin.H{
		"service": "marketing-email-service",
		"version": version,
		"status":  "ok",
	})
}

func emailPreferencePrivacy(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Robots-Tag", "noindex, nofollow")
	c.Next()
}

func respondError(c *gin.Context, status int, code, message string) {
	c.JSON(status, gin.H{"error": code, "message": message})
}

func emailPreferenceError(c *gin.Context, err error) {
	status := http.StatusInternalServerError
	message := "email preferences unavailable"
	switch {
	case errors.Is(err, ErrStoreNotInitialized):
		status = http.StatusServiceUnavailable
	case errors.Is(err, ErrEmailPreferenceConflict):
		status = http.StatusConflict
		message = err.Error()
	case errors.Is(err, ErrInvalidEmailPreferenceToken):
		status = http.StatusUnauthorized
		message = err.Error()
	}
	c.JSON(status, gin.H{"error": message})
}

func emailCampaignError(c *gin.Context, err error) {
	if errors.Is(err, ErrEmailQueueConflict) {
		respondError(c, http.StatusConflict, "email_queue_conflict", err.Error())
		return
	}
	if errors.Is(err, ErrNotFound) {
		respondError(c, http.StatusNotFound, "not_found", "email record not found")
		return
	}
	emailPreferenceError(c, err)
}

func (s Server) requireRoot(c *gin.Context) (*auth.UserInfo, bool) {
	if s.Verifier == nil {
		respondError(c, http.StatusServiceUnavailable, "auth_not_configured", "authentication verifier unavailable")
		return nil, false
	}
	return s.Verifier.RequireEmailRoot(c)
}

func (s Server) emailPreferenceIdentity(c *gin.Context, purpose string) (*AccountUser, bool) {
	if s.Service == nil || s.Service.Store() == nil {
		emailPreferenceError(c, ErrStoreNotInitialized)
		return nil, false
	}
	token := strings.TrimSpace(c.Query("key"))
	if token == "" {
		if s.Verifier == nil {
			respondError(c, http.StatusUnauthorized, "unauthorized", "authentication required")
			return nil, false
		}
		info, status, code, msg := s.Verifier.AuthenticateRequest(c)
		if info == nil {
			respondError(c, status, code, msg)
			return nil, false
		}
		if s.Service.directory != nil {
			user, err := s.Service.directory.GetUserByID(c.Request.Context(), info.ID)
			if err != nil {
				emailPreferenceError(c, ErrInvalidEmailPreferenceToken)
				return nil, false
			}
			return user, true
		}
		return &AccountUser{
			ID:       info.ID,
			Email:    info.Email,
			Role:     info.Role,
			Groups:   info.Groups,
			Active:   info.Active,
			ReadOnly: info.ReadOnly,
		}, true
	}

	record, err := s.Service.Store().ResolveEmailPreferenceToken(c.Request.Context(), token, purpose)
	if err != nil {
		emailPreferenceError(c, err)
		return nil, false
	}
	if s.Service.directory == nil {
		return &AccountUser{ID: record.UserID, Email: record.Email, Active: true, Role: "user"}, true
	}
	user, err := s.Service.directory.GetUserByID(c.Request.Context(), record.UserID)
	if err != nil || !strings.EqualFold(strings.TrimSpace(user.Email), record.Email) {
		emailPreferenceError(c, ErrInvalidEmailPreferenceToken)
		return nil, false
	}
	return user, true
}

func (s Server) getEmailPreferences(c *gin.Context) {
	user, ok := s.emailPreferenceIdentity(c, "preferences")
	if !ok {
		return
	}
	p, err := s.Service.Store().GetEmailPreferences(c.Request.Context(), user.ID)
	if err != nil {
		emailPreferenceError(c, err)
		return
	}
	c.JSON(http.StatusOK, p)
}

func (s Server) putEmailPreferences(c *gin.Context) {
	user, ok := s.emailPreferenceIdentity(c, "preferences")
	if !ok {
		return
	}
	if user.ReadOnly {
		respondError(c, http.StatusForbidden, "read_only_account", "read-only account")
		return
	}
	var p EmailPreferences
	if c.ShouldBindJSON(&p) != nil || (p.Frequency != "monthly" && p.Frequency != "important") {
		respondError(c, http.StatusBadRequest, "invalid_request", "invalid preferences")
		return
	}
	source := "account_settings"
	if strings.TrimSpace(c.Query("key")) != "" {
		source = "email_preference_link"
	}
	saved, err := s.Service.Store().SaveEmailPreferences(c.Request.Context(), user.ID, p, source)
	if err != nil {
		emailPreferenceError(c, err)
		return
	}
	c.JSON(http.StatusOK, saved)
}

func (s Server) unsubscribeEmail(c *gin.Context) {
	user, ok := s.emailPreferenceIdentity(c, "unsubscribe")
	if !ok {
		return
	}
	if err := s.Service.Store().UnsubscribeEmail(c.Request.Context(), user.ID, "unsubscribe_link"); err != nil {
		emailPreferenceError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s Server) getEmailManagement(c *gin.Context) {
	if _, ok := s.requireRoot(c); !ok {
		return
	}
	settings, err := s.Service.Store().GetEmailManagementSettings(c.Request.Context())
	if err != nil {
		emailPreferenceError(c, err)
		return
	}
	c.JSON(http.StatusOK, settings)
}

func (s Server) putEmailManagement(c *gin.Context) {
	actor, ok := s.requireRoot(c)
	if !ok {
		return
	}
	var settings EmailManagementSettings
	if c.ShouldBindJSON(&settings) != nil {
		respondError(c, http.StatusBadRequest, "invalid_request", "invalid settings")
		return
	}
	validated, err := ValidateEmailManagementSettings(settings)
	if err != nil {
		respondError(c, http.StatusBadRequest, "invalid_settings", err.Error())
		return
	}
	saved, err := s.Service.Store().SaveEmailManagementSettings(c.Request.Context(), validated, actor.ID)
	if err != nil {
		emailPreferenceError(c, err)
		return
	}
	c.JSON(http.StatusOK, saved)
}

func (s Server) previewMarketingFooter(c *gin.Context) {
	actor, ok := s.requireRoot(c)
	if !ok {
		return
	}
	settings, err := s.Service.Store().GetEmailManagementSettings(c.Request.Context())
	if err != nil {
		emailPreferenceError(c, err)
		return
	}
	if _, err = ValidateEmailManagementSettings(settings); err != nil {
		respondError(c, http.StatusBadRequest, "settings_required", "save sender identity first")
		return
	}
	pref, err := s.Service.Store().IssueEmailPreferenceToken(c.Request.Context(), actor.ID, actor.Email, "preferences")
	if err != nil {
		emailPreferenceError(c, err)
		return
	}
	unsub, err := s.Service.Store().IssueEmailPreferenceToken(c.Request.Context(), actor.ID, actor.Email, "unsubscribe")
	if err != nil {
		emailPreferenceError(c, err)
		return
	}
	prefURL := settings.ConsoleURL + "/email/preferences?key=" + pref
	unsubURL := settings.ConsoleURL + "/email/unsubscribe?key=" + unsub
	oneClickURL := settings.ConsoleURL + "/api/auth/email-unsubscribe?key=" + unsub
	plain, body := RenderMarketingFooter(settings, prefURL, unsubURL)
	c.JSON(http.StatusOK, gin.H{
		"plainBody":      plain,
		"htmlBody":       body,
		"preferencesUrl": prefURL,
		"unsubscribeUrl": unsubURL,
		"oneClickUrl":    oneClickURL,
	})
}

func (s Server) listEmailCampaigns(c *gin.Context) {
	if _, ok := s.requireRoot(c); !ok {
		return
	}
	rows, err := s.Service.Store().ListEmailCampaigns(c.Request.Context())
	if err != nil {
		emailCampaignError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"campaigns":         rows,
		"senderReady":       s.Service.SenderConfigured(),
		"backgroundEnabled": s.Service.WorkerEnabled(),
	})
}

func (s Server) createEmailCampaign(c *gin.Context) {
	actor, ok := s.requireRoot(c)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 20*1024)
	var req EmailCampaign
	if c.ShouldBindJSON(&req) != nil {
		respondError(c, http.StatusBadRequest, "invalid_request", "invalid email campaign")
		return
	}
	if err := ValidateEmailCampaign(req); err != nil {
		respondError(c, http.StatusBadRequest, "invalid_campaign", err.Error())
		return
	}
	row, err := s.Service.Store().CreateEmailCampaign(c.Request.Context(), req, actor.ID)
	if err != nil {
		emailCampaignError(c, err)
		return
	}
	c.JSON(http.StatusCreated, row)
}

func (s Server) updateEmailCampaign(c *gin.Context) {
	if _, ok := s.requireRoot(c); !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 20*1024)
	var req EmailCampaign
	if c.ShouldBindJSON(&req) != nil {
		respondError(c, http.StatusBadRequest, "invalid_request", "invalid campaign")
		return
	}
	req.ID = c.Param("campaignId")
	if err := ValidateEmailCampaign(req); err != nil {
		respondError(c, http.StatusBadRequest, "invalid_campaign", err.Error())
		return
	}
	if err := s.Service.Store().SaveEmailCampaign(c.Request.Context(), req); err != nil {
		emailCampaignError(c, err)
		return
	}
	row, err := s.Service.Store().GetEmailCampaign(c.Request.Context(), req.ID)
	if err != nil {
		emailCampaignError(c, err)
		return
	}
	c.JSON(http.StatusOK, row)
}

func (s Server) previewEmailCampaign(c *gin.Context) {
	if _, ok := s.requireRoot(c); !ok {
		return
	}
	row, err := s.Service.Store().GetEmailCampaign(c.Request.Context(), c.Param("campaignId"))
	if err != nil {
		emailCampaignError(c, err)
		return
	}
	recipients, matched, err := s.Service.CollectEmailRecipients(c.Request.Context(), row)
	if err != nil {
		emailCampaignError(c, err)
		return
	}
	plain, body := RenderAnnouncement("AD: "+row.Subject, row.Body, row.ActionLabel, row.ActionURL, "")
	c.JSON(http.StatusOK, gin.H{
		"version":        row.Version,
		"recipients":     len(recipients),
		"audienceDigest": EmailAudienceDigest(recipients),
		"matched":        matched,
		"excluded":       matched - len(recipients),
		"plainBody":      plain,
		"htmlBody":       body,
	})
}

func (s Server) launchEmailCampaign(c *gin.Context) {
	if _, ok := s.requireRoot(c); !ok {
		return
	}
	if !s.Service.SenderConfigured() {
		respondError(c, http.StatusServiceUnavailable, "smtp_unavailable", "SMTP sender is not configured")
		return
	}
	var req struct {
		Version        uint64 `json:"version"`
		Recipients     int    `json:"recipients"`
		AudienceDigest string `json:"audienceDigest"`
	}
	if c.ShouldBindJSON(&req) != nil {
		respondError(c, http.StatusBadRequest, "invalid_request", "preview and confirm the campaign first")
		return
	}
	row, err := s.Service.Store().GetEmailCampaign(c.Request.Context(), c.Param("campaignId"))
	if err != nil {
		emailCampaignError(c, err)
		return
	}
	if row.Version != req.Version || row.Status != "draft" {
		emailCampaignError(c, ErrEmailQueueConflict)
		return
	}
	settings, err := s.Service.Store().GetEmailManagementSettings(c.Request.Context())
	if err != nil {
		emailCampaignError(c, err)
		return
	}
	if _, err = ValidateEmailManagementSettings(settings); err != nil {
		respondError(c, http.StatusBadRequest, "settings_required", err.Error())
		return
	}
	recipients, _, err := s.Service.CollectEmailRecipients(c.Request.Context(), row)
	if err != nil {
		emailCampaignError(c, err)
		return
	}
	if len(recipients) != req.Recipients || len(recipients) == 0 || EmailAudienceDigest(recipients) != req.AudienceDigest {
		respondError(c, http.StatusConflict, "audience_changed", "recipient count changed or is zero; preview again")
		return
	}
	now := time.Now().UTC()
	deliveries := make([]EmailDelivery, 0, len(recipients))
	for _, u := range recipients {
		deliveries = append(deliveries, NewEmailDelivery(u, row.ID, "", row.Subject, row.Body, row.ActionLabel, row.ActionURL, "productUpdates", row.DeliveryMode, row.Audience, now))
	}
	if err = s.Service.Store().QueueEmailCampaign(c.Request.Context(), row, deliveries); err != nil {
		emailCampaignError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"queued": len(deliveries)})
}

func (s Server) cancelEmailCampaign(c *gin.Context) {
	if _, ok := s.requireRoot(c); !ok {
		return
	}
	if err := s.Service.Store().CancelEmailCampaign(c.Request.Context(), c.Param("campaignId")); err != nil {
		emailCampaignError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s Server) emailCampaignDeliveries(c *gin.Context) {
	if _, ok := s.requireRoot(c); !ok {
		return
	}
	id := c.Param("campaignId")
	if id == "all" {
		id = ""
	}
	stats, err := s.Service.Store().EmailDeliveryStats(c.Request.Context(), id)
	if err != nil {
		emailCampaignError(c, err)
		return
	}
	rows, err := s.Service.Store().ListEmailDeliveries(c.Request.Context(), id)
	if err != nil {
		emailCampaignError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"stats": stats, "deliveries": rows})
}

func (s Server) retryEmailDelivery(c *gin.Context) {
	if _, ok := s.requireRoot(c); !ok {
		return
	}
	var req struct {
		AcknowledgeUnknown bool `json:"acknowledgeUnknown"`
	}
	if c.ShouldBindJSON(&req) != nil {
		respondError(c, http.StatusBadRequest, "invalid_request", "invalid retry request")
		return
	}
	if err := s.Service.Store().RetryEmailDelivery(c.Request.Context(), c.Param("deliveryId"), req.AcknowledgeUnknown); err != nil {
		emailCampaignError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s Server) confirmEmailAcceptance(c *gin.Context) {
	if _, ok := s.requireRoot(c); !ok {
		return
	}
	var req struct {
		Confirmed bool `json:"confirmed"`
	}
	if c.ShouldBindJSON(&req) != nil || !req.Confirmed {
		respondError(c, http.StatusBadRequest, "confirmation_required", "confirm provider acceptance before resolving")
		return
	}
	if err := s.Service.Store().ConfirmEmailAcceptance(c.Request.Context(), c.Param("deliveryId")); err != nil {
		emailCampaignError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s Server) dispatchEmails(c *gin.Context) {
	if _, ok := s.requireRoot(c); !ok {
		return
	}
	if !s.Service.SenderConfigured() {
		respondError(c, http.StatusServiceUnavailable, "smtp_unavailable", "SMTP sender is not configured")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 45*time.Second)
	defer cancel()
	n, err := s.Service.DispatchBatch(ctx, 10)
	if err != nil {
		emailCampaignError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"processed": n})
}

func (s Server) getEmailOnboarding(c *gin.Context) {
	if _, ok := s.requireRoot(c); !ok {
		return
	}
	rows, err := s.Service.Store().ListOnboardingSteps(c.Request.Context())
	if err != nil {
		emailCampaignError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"steps":   rows,
		"presets": DefaultOnboardingSteps(time.Now().UTC()),
	})
}

func (s Server) putEmailOnboarding(c *gin.Context) {
	actor, ok := s.requireRoot(c)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64*1024)
	var row EmailOnboardingStep
	if c.ShouldBindJSON(&row) != nil {
		respondError(c, http.StatusBadRequest, "invalid_request", "invalid onboarding step")
		return
	}
	row.ID = c.Param("stepId")
	if row.Enabled {
		if !s.Service.SenderConfigured() {
			respondError(c, http.StatusServiceUnavailable, "smtp_unavailable", "configure SMTP before enabling onboarding")
			return
		}
		settings, err := s.Service.Store().GetEmailManagementSettings(c.Request.Context())
		if err != nil {
			emailCampaignError(c, err)
			return
		}
		if _, err = ValidateEmailManagementSettings(settings); err != nil {
			respondError(c, http.StatusBadRequest, "settings_required", err.Error())
			return
		}
	}
	if err := s.Service.Store().SaveOnboardingStep(c.Request.Context(), row, actor.ID); err != nil {
		if errors.Is(err, ErrEmailQueueConflict) || errors.Is(err, ErrStoreNotInitialized) {
			emailCampaignError(c, err)
		} else {
			respondError(c, http.StatusBadRequest, "invalid_step", err.Error())
		}
		return
	}
	c.Status(http.StatusNoContent)
}

func (s Server) manageEmailSuppressions(c *gin.Context) {
	actor, ok := s.requireRoot(c)
	if !ok {
		return
	}
	if c.Request.Method == http.MethodPut {
		var req struct {
			Email  string `json:"email"`
			Reason string `json:"reason"`
		}
		if c.ShouldBindJSON(&req) != nil {
			respondError(c, http.StatusBadRequest, "invalid_request", "invalid suppression")
			return
		}
		address, err := mail.ParseAddress(req.Email)
		if err != nil || address.Address != req.Email || (req.Reason != "bounce" && req.Reason != "complaint") {
			respondError(c, http.StatusBadRequest, "invalid_request", "valid email and bounce/complaint reason required")
			return
		}
		if err = s.Service.Store().PutEmailSuppression(c.Request.Context(), req.Email, req.Reason, actor.ID); err != nil {
			emailCampaignError(c, err)
			return
		}
	}
	rows, err := s.Service.Store().ListEmailSuppressions(c.Request.Context())
	if err != nil {
		emailCampaignError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"suppressions": rows})
}

func (s Server) internalEnrollOnboarding(c *gin.Context) {
	var req struct {
		UserID string `json:"userId"`
	}
	if c.ShouldBindJSON(&req) != nil || strings.TrimSpace(req.UserID) == "" {
		respondError(c, http.StatusBadRequest, "invalid_request", "userId is required")
		return
	}
	if s.Service == nil || s.Service.directory == nil {
		respondError(c, http.StatusServiceUnavailable, "directory_unavailable", "account directory is unavailable")
		return
	}
	user, err := s.Service.directory.GetUserByID(c.Request.Context(), strings.TrimSpace(req.UserID))
	if err != nil {
		if errors.Is(err, ErrAccountNotFound) {
			respondError(c, http.StatusNotFound, "user_not_found", "account user not found")
			return
		}
		respondError(c, http.StatusInternalServerError, "lookup_failed", "failed to load user")
		return
	}
	if err := s.Service.EnrollEmailOnboarding(c.Request.Context(), user); err != nil {
		emailCampaignError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"enrolled": true, "userId": user.ID})
}

func (s Server) internalDispatchEmails(c *gin.Context) {
	if s.Service == nil || !s.Service.SenderConfigured() {
		respondError(c, http.StatusServiceUnavailable, "smtp_unavailable", "SMTP sender is not configured")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 45*time.Second)
	defer cancel()
	n, err := s.Service.DispatchBatch(ctx, 10)
	if err != nil {
		emailCampaignError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"processed": n})
}
