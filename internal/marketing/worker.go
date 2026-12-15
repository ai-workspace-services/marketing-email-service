package marketing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"html"
	"log/slog"
	"net/textproto"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

var ErrMarketingSuppressed = errors.New("marketing recipient has not consented to this category or frequency")

// ServiceConfig configures the marketing email service and background worker.
type ServiceConfig struct {
	Sender           Sender
	SenderConfigured bool
	PollInterval     time.Duration
	WorkerEnabled    bool
	Version          string
}

// PollIntervalFromEnv resolves MARKETING_EMAIL_POLL_INTERVAL (default 60s).
func PollIntervalFromEnv() time.Duration {
	for _, key := range []string{"MARKETING_EMAIL_POLL_INTERVAL", "ACCOUNTS_MARKETING_EMAIL_POLL_INTERVAL"} {
		if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
			if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
				return parsed
			}
		}
	}
	return 60 * time.Second
}

// Service coordinates marketing campaigns, onboarding sequences, consent checks, and SMTP dispatch.
type Service struct {
	store            *Store
	directory        AccountDirectory
	sender           Sender
	senderConfigured bool
	pollInterval     time.Duration
	workerEnabled    bool
	version          string

	mu          sync.Mutex
	workerAfter string
}

// NewService creates a Service instance.
func NewService(store *Store, directory AccountDirectory, cfg ServiceConfig) *Service {
	sender := cfg.Sender
	if sender == nil {
		sender = NoopSender
	}
	interval := cfg.PollInterval
	if interval <= 0 {
		interval = PollIntervalFromEnv()
	}
	return &Service{
		store:            store,
		directory:        directory,
		sender:           sender,
		senderConfigured: cfg.SenderConfigured && cfg.Sender != nil,
		pollInterval:     interval,
		workerEnabled:    cfg.WorkerEnabled,
		version:          strings.TrimSpace(cfg.Version),
	}
}

func (s *Service) Store() *Store { return s.store }

func (s *Service) SenderConfigured() bool { return s.senderConfigured }

func (s *Service) WorkerEnabled() bool { return s.workerEnabled }

func (s *Service) PollInterval() time.Duration { return s.pollInterval }

func (s *Service) SetSender(sender Sender, configured bool) {
	if sender == nil {
		sender = NoopSender
		configured = false
	}
	s.sender = sender
	s.senderConfigured = configured
}

// SendEmail delivers a single constructed email via the configured sender.
func (s *Service) SendEmail(ctx context.Context, msg EmailMessage) error {
	if s == nil || !s.senderConfigured || s.sender == nil {
		return errors.New("smtp_unavailable")
	}
	return s.sender.Send(ctx, msg)
}

func onboardingCategory(id string) string {
	switch id {
	case "hello":
		return ""
	case "first_steps":
		return "tutorials"
	case "discover_more":
		return "offers"
	default:
		return "tutorials"
	}
}

func mergeBilingual(step EmailOnboardingStep) (string, string, string) {
	subject := step.Subject
	if strings.TrimSpace(step.SubjectEn) != "" {
		merged := step.Subject + " | " + step.SubjectEn
		if len(merged) <= 200 {
			subject = merged
		}
	}
	body := step.Body
	if strings.TrimSpace(step.BodyEn) != "" {
		body = step.Body + "\n\n----------------------------------------\nEnglish\n\n" + step.BodyEn
	}
	actionLabel := step.ActionLabel
	if strings.TrimSpace(step.ActionLabelEn) != "" {
		actionLabel = step.ActionLabel + " / " + step.ActionLabelEn
	}
	return subject, body, actionLabel
}

func recipientDisplayName(u *AccountUser) string {
	if u == nil {
		return ""
	}
	if name := strings.TrimSpace(u.Name); name != "" {
		return name
	}
	email := strings.TrimSpace(u.Email)
	if at := strings.IndexByte(email, '@'); at > 0 {
		return email[:at]
	}
	return email
}

func applyEmailVariables(text, name string, settings EmailManagementSettings, now time.Time) string {
	text = strings.ReplaceAll(text, "{{name}}", name)
	slackURL := strings.TrimSpace(settings.SlackInviteURL)
	if slackURL != "" && settings.SlackInviteExpiresAt != nil && !now.Before(*settings.SlackInviteExpiresAt) {
		slackURL = ""
	}
	if slackURL != "" {
		return strings.ReplaceAll(text, "{{slack_url}}", slackURL)
	}
	if !strings.Contains(text, "{{slack_url}}") {
		return text
	}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.Contains(line, "{{slack_url}}") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// RenderAnnouncement renders subject/body/CTA into plain text and HTML parts.
func RenderAnnouncement(subject, body, label, link, name string) (string, string) {
	subject = strings.ReplaceAll(subject, "{{name}}", name)
	body = strings.ReplaceAll(body, "{{name}}", name)
	plain := subject + "\n\n" + body
	rendered := "<h1>" + html.EscapeString(subject) + "</h1><p>" + strings.ReplaceAll(html.EscapeString(body), "\n", "<br>") + "</p>"
	if link != "" {
		plain += "\n\n" + label + ": " + link
		rendered += "<p><a href=\"" + html.EscapeString(link) + "\">" + html.EscapeString(label) + "</a></p>"
	}
	return plain, rendered
}

// formatEmailIdentity formats the footer sender identity, omitting empty optional fields.
func formatEmailIdentity(settings EmailManagementSettings) string {
	parts := make([]string, 0, 3)
	for _, v := range []string{settings.CompanyName, settings.PostalAddress, settings.ContactEmail} {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, " · ")
}

// RenderMarketingFooter renders the compliance footer with preference and unsubscribe links.
func RenderMarketingFooter(settings EmailManagementSettings, prefURL, unsubURL string) (string, string) {
	reason := "你收到此邮件，是因为你已订阅相应类别的产品更新与优惠。"
	notice := "退订不会取消套餐；必要的账户、安全与账单通知仍会发送。"
	identity := formatEmailIdentity(settings)
	plain := reason + "\n管理邮件偏好：" + prefURL + "\n取消全部营销邮件：" + unsubURL + "\n" + notice + "\n" + identity
	body := "<footer><p>" + reason + "</p><p><a href=\"" + html.EscapeString(prefURL) + "\">管理邮件偏好</a> · <a href=\"" + html.EscapeString(unsubURL) + "\">取消全部营销邮件</a></p><p>" + notice + "</p><p>" + html.EscapeString(identity) + "</p></footer>"
	return plain, body
}

func EmailAudienceDigest(users []AccountUser) string {
	sum := sha256.New()
	for _, u := range users {
		sum.Write([]byte(u.ID + "\n" + strings.ToLower(u.Email) + "\n"))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func NewEmailDelivery(u AccountUser, campaignID, stepID, subject, body, label, link, category, mode, audience string, due time.Time) EmailDelivery {
	key := "campaign:" + campaignID + ":" + u.ID
	if stepID != "" {
		key = "onboarding:" + stepID + ":" + u.ID
	}
	now := time.Now().UTC()
	return EmailDelivery{
		ID:           uuid.NewString(),
		DedupeKey:    key,
		CampaignID:   campaignID,
		StepID:       stepID,
		UserID:       u.ID,
		Email:        strings.ToLower(strings.TrimSpace(u.Email)),
		Subject:      subject,
		Body:         body,
		ActionLabel:  label,
		ActionURL:    link,
		Category:     category,
		DeliveryMode: mode,
		Audience:     audience,
		Status:       "queued",
		DueAt:        due,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
}

func subscriptionValidityActive(user *AccountUser, now time.Time) bool {
	if user == nil || user.SubscriptionValidUntil == nil {
		return false
	}
	if user.SubscriptionValidFrom != nil && now.UTC().Before(user.SubscriptionValidFrom.UTC()) {
		return false
	}
	end := user.SubscriptionValidUntil.UTC()
	expiresAt := time.Date(end.Year(), end.Month(), end.Day()+1, 0, 0, 0, 0, time.UTC)
	return now.UTC().Before(expiresAt)
}

func subscriptionMetaTime(meta map[string]any, key string) time.Time {
	if len(meta) == 0 {
		return time.Time{}
	}
	raw, ok := meta[key]
	if !ok || raw == nil {
		return time.Time{}
	}
	switch v := raw.(type) {
	case time.Time:
		return v.UTC()
	case string:
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
			if parsed, err := time.Parse(layout, strings.TrimSpace(v)); err == nil {
				return parsed.UTC()
			}
		}
	}
	return time.Time{}
}

func (s *Service) subscriptionEffectivePeriodEnd(ctx context.Context, sub *Subscription) (time.Time, error) {
	if sub == nil {
		return time.Time{}, nil
	}
	base := subscriptionMetaTime(sub.Meta, "expiresAt")
	if s.directory == nil {
		return base, nil
	}
	extended, err := s.directory.ReferralExtensionEnd(ctx, sub.ID)
	if err != nil {
		return time.Time{}, err
	}
	if !extended.IsZero() {
		return extended.UTC(), nil
	}
	return base, nil
}

// EmailAudienceMatches evaluates persisted team membership and billing facts for campaign targeting.
func (s *Service) EmailAudienceMatches(ctx context.Context, u *AccountUser, audience string, now time.Time) (bool, error) {
	if u == nil || !u.Active || !u.EmailVerified || !strings.EqualFold(u.Role, "user") || u.ReadOnly {
		return false, nil
	}
	if audience == "all" {
		return true, nil
	}
	team := false
	if s.directory != nil {
		member, err := s.directory.GetNetworkMembership(ctx, u.ID)
		if err != nil {
			return false, err
		}
		if member.TeamID != "" {
			teams, err := s.directory.ListNetworkTeams(ctx)
			if err != nil {
				return false, err
			}
			for _, t := range teams {
				if t.ID == member.TeamID && t.Active && !now.Before(t.ValidFrom) && now.Before(t.ValidUntil) {
					team = true
					break
				}
			}
		}
	}
	if audience == "team" {
		return team, nil
	}
	if team {
		return false, nil
	}
	subscribed := subscriptionValidityActive(u, now)
	if s.directory != nil {
		subs, err := s.directory.ListSubscriptionsByUser(ctx, u.ID)
		if err != nil {
			return false, err
		}
		for i := range subs {
			sub := &subs[i]
			if sub.Kind != "subscription" {
				continue
			}
			status := strings.ToLower(sub.Status)
			if status == "active" || status == "trialing" || status == "canceling" || status == "canceled" || status == "cancelled" {
				end, err := s.subscriptionEffectivePeriodEnd(ctx, sub)
				if err != nil {
					return false, err
				}
				if !end.IsZero() && now.Before(end) {
					subscribed = true
				}
			}
		}
	}
	if audience == "subscriber" {
		return subscribed, nil
	}
	return !subscribed, nil
}

// CollectEmailRecipients resolves eligible, consented, unsuppressed recipients for campaign.
func (s *Service) CollectEmailRecipients(ctx context.Context, campaign EmailCampaign) ([]AccountUser, int, error) {
	if s.directory == nil {
		return []AccountUser{}, 0, nil
	}
	var after string
	result := []AccountUser{}
	matched := 0
	now := time.Now().UTC()
	for {
		page, err := s.directory.ListUsersPage(ctx, after, 200)
		if err != nil {
			return nil, 0, err
		}
		if len(page) == 0 {
			break
		}
		for i := range page {
			u := page[i]
			match, err := s.EmailAudienceMatches(ctx, &u, campaign.Audience, now)
			if err != nil {
				return nil, 0, err
			}
			if !match {
				continue
			}
			matched++
			suppressed, err := s.store.EmailSuppressed(ctx, u.Email)
			if err != nil {
				return nil, 0, err
			}
			if suppressed {
				continue
			}
			blocked, err := s.directory.IsBlacklisted(ctx, u.Email)
			if err != nil {
				return nil, 0, err
			}
			if blocked {
				continue
			}
			p, err := s.store.GetEmailPreferences(ctx, u.ID)
			if err != nil {
				return nil, 0, err
			}
			if !EmailCategoryAllowed(p, "productUpdates") || p.Frequency != campaign.DeliveryMode {
				continue
			}
			allowed, err := s.store.EmailFrequencyAvailable(ctx, u.ID, p.Frequency, now)
			if err != nil {
				return nil, 0, err
			}
			if !allowed {
				continue
			}
			result = append(result, u)
			if len(result) > 10000 {
				return nil, 0, errors.New("audience exceeds 10000 recipients; split the campaign")
			}
		}
		after = page[len(page)-1].ID
	}
	return result, matched, nil
}

// PrepareEmail enforces marketing consent, attaches compliance footers and one-click unsubscribe headers,
// and rechecks consent immediately before SMTP handoff.
func (s *Service) PrepareEmail(ctx context.Context, msg EmailMessage) (EmailMessage, error) {
	if msg.Marketing == nil {
		return msg, nil
	}
	target := msg.Marketing
	if s.directory == nil {
		return msg, ErrMarketingSuppressed
	}
	user, err := s.directory.GetUserByID(ctx, target.UserID)
	if err != nil || user == nil || !user.Active || !user.EmailVerified || (target.ExpectedEmail != "" && !strings.EqualFold(strings.TrimSpace(user.Email), target.ExpectedEmail)) {
		return msg, ErrMarketingSuppressed
	}
	p, err := s.store.GetEmailPreferences(ctx, user.ID)
	if err != nil {
		return msg, err
	}
	if (p.Frequency != "important" && p.Frequency != "monthly") || !EmailCategoryAllowed(p, target.Category) || (p.Frequency == "important" && !target.Important) || (p.Frequency == "monthly" && !target.MonthlyDigest) {
		return msg, ErrMarketingSuppressed
	}
	settings, err := s.store.GetEmailManagementSettings(ctx)
	if err != nil {
		return msg, err
	}
	if _, err = ValidateEmailManagementSettings(settings); err != nil {
		return msg, err
	}
	pref, err := s.store.IssueEmailPreferenceToken(ctx, user.ID, user.Email, "preferences")
	if err != nil {
		return msg, err
	}
	unsub, err := s.store.IssueEmailPreferenceToken(ctx, user.ID, user.Email, "unsubscribe")
	if err != nil {
		return msg, err
	}
	plain, body := RenderMarketingFooter(settings, settings.ConsoleURL+"/email/preferences?key="+pref, settings.ConsoleURL+"/email/unsubscribe?key="+unsub)
	msg.To = []string{user.Email}
	msg.PlainBody = strings.TrimSpace(msg.PlainBody) + "\n\n" + plain
	if msg.HTMLBody != "" {
		if index := strings.LastIndex(strings.ToLower(msg.HTMLBody), "</body>"); index >= 0 {
			msg.HTMLBody = msg.HTMLBody[:index] + body + msg.HTMLBody[index:]
		} else {
			msg.HTMLBody = strings.TrimSpace(msg.HTMLBody) + body
		}
	}
	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(msg.Subject)), "AD:") {
		msg.Subject = "AD: " + msg.Subject
	}
	msg.ConsentVersion = p.Version
	msg.UnsubscribeURL = settings.ConsoleURL + "/api/auth/email-unsubscribe?key=" + unsub

	latest, err := s.store.GetEmailPreferences(ctx, user.ID)
	if err != nil {
		return msg, err
	}
	if latest.Version != p.Version {
		return msg, ErrMarketingSuppressed
	}
	return msg, nil
}

// DeliverEmail prepares and sends a single message through the configured SMTP sender.
func (s *Service) DeliverEmail(ctx context.Context, msg EmailMessage) error {
	prepared, err := s.PrepareEmail(ctx, msg)
	if err != nil {
		return err
	}
	return s.sender.Send(ctx, prepared)
}

// EnrollEmailOnboarding idempotently queues enabled onboarding steps for newly created verified users.
func (s *Service) EnrollEmailOnboarding(ctx context.Context, u *AccountUser) error {
	if s.store == nil || s.store.DB() == nil || u == nil || !u.Active || !u.EmailVerified || !strings.EqualFold(u.Role, "user") || u.ReadOnly {
		return nil
	}
	steps, err := s.store.ListOnboardingSteps(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	freeChecked := false
	freeMatch := false
	rows := make([]EmailDelivery, 0, len(steps))
	for _, step := range steps {
		if !step.Enabled || u.CreatedAt.IsZero() || u.CreatedAt.Before(step.ActivatedAt) {
			continue
		}
		if step.MaxAgeHours > 0 && now.After(u.CreatedAt.UTC().Add(time.Duration(step.MaxAgeHours)*time.Hour)) {
			continue
		}
		if step.SkipPaidSubscribers {
			if !freeChecked {
				freeMatch, err = s.EmailAudienceMatches(ctx, u, "free", now)
				if err != nil {
					return err
				}
				freeChecked = true
			}
			if !freeMatch {
				continue
			}
		}
		category := onboardingCategory(step.ID)
		subject, body, actionLabel := mergeBilingual(step)
		rows = append(rows, NewEmailDelivery(
			*u,
			"",
			step.ID,
			subject,
			body,
			actionLabel,
			step.ActionURL,
			category,
			"important",
			"all",
			u.CreatedAt.UTC().Add(time.Duration(step.DelayHours)*time.Hour),
		))
	}
	return s.store.InsertEmailDeliveries(ctx, rows)
}

// DispatchBatch claims and processes up to limit due email deliveries.
func (s *Service) DispatchBatch(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	for i := 0; i < limit; i++ {
		if ctx.Err() != nil {
			return i, ctx.Err()
		}
		row, err := s.store.ClaimEmailDelivery(ctx, time.Now().UTC())
		if errors.Is(err, ErrNoEmailDelivery) {
			return i, nil
		}
		if err != nil {
			return i, err
		}
		if err = s.ProcessDelivery(ctx, row); err != nil {
			return i, err
		}
	}
	return limit, nil
}

// ProcessDelivery evaluates live eligibility, consent, predecessor status, and executes SMTP send.
func (s *Service) ProcessDelivery(ctx context.Context, row EmailDelivery) error {
	finish := func(status, reason string) error {
		if status == "retry" && row.Attempts >= 3 {
			status = "failed"
		}
		return s.store.FinishEmailDelivery(ctx, row, status, reason, time.Now().UTC().Add(time.Minute*time.Duration(row.Attempts*row.Attempts)))
	}
	if s.directory == nil {
		return finish("retry", "account_directory_unavailable")
	}
	u, err := s.directory.GetUserByID(ctx, row.UserID)
	if err != nil {
		if errors.Is(err, ErrAccountNotFound) {
			return finish("suppressed", "account_missing")
		}
		return finish("retry", "account_lookup_unavailable")
	}
	if !u.Active || !u.EmailVerified || !strings.EqualFold(u.Email, row.Email) {
		return finish("suppressed", "account_or_mailbox_changed")
	}
	suppressed, err := s.store.EmailSuppressed(ctx, u.Email)
	if err != nil {
		return finish("retry", "suppression_lookup_unavailable")
	}
	if suppressed {
		return finish("suppressed", "delivery_suppression")
	}
	blocked, err := s.directory.IsBlacklisted(ctx, u.Email)
	if err != nil {
		return finish("retry", "blacklist_lookup_unavailable")
	}
	if blocked {
		return finish("suppressed", "email_blacklisted")
	}

	now := time.Now().UTC()
	if row.StepID != "" {
		steps, err := s.store.ListOnboardingSteps(ctx)
		if err != nil {
			return finish("retry", "onboarding_lookup_unavailable")
		}
		var matchedStep *EmailOnboardingStep
		for i := range steps {
			if steps[i].ID == row.StepID {
				matchedStep = &steps[i]
				break
			}
		}
		if matchedStep == nil || !matchedStep.Enabled || row.CreatedAt.Before(matchedStep.ActivatedAt) {
			return finish("cancelled", "onboarding_disabled")
		}
		if matchedStep.MaxAgeHours > 0 && now.After(u.CreatedAt.UTC().Add(time.Duration(matchedStep.MaxAgeHours)*time.Hour)) {
			return finish("cancelled", "window_expired")
		}
		if matchedStep.SkipPaidSubscribers {
			freeMatch, err := s.EmailAudienceMatches(ctx, u, "free", now)
			if err != nil {
				return finish("retry", "audience_lookup_unavailable")
			}
			if !freeMatch {
				return finish("suppressed", "paid_subscriber_skipped")
			}
		}
	} else {
		campaign, err := s.store.GetEmailCampaign(ctx, row.CampaignID)
		if err != nil {
			return finish("retry", "campaign_lookup_unavailable")
		}
		if campaign.Status == "cancelled" {
			return finish("cancelled", "campaign_cancelled")
		}
		match, err := s.EmailAudienceMatches(ctx, u, row.Audience, now)
		if err != nil {
			return finish("retry", "audience_lookup_unavailable")
		}
		if !match {
			return finish("suppressed", "audience_changed")
		}
	}

	if row.Category != "" {
		p, err := s.store.GetEmailPreferences(ctx, u.ID)
		if err != nil {
			return finish("retry", "consent_lookup_unavailable")
		}
		if !EmailCategoryAllowed(p, row.Category) {
			return finish("suppressed", "consent_revoked")
		}
	}
	if row.StepID != "" {
		ready, err := s.store.OnboardingPredecessorSent(ctx, row)
		if errors.Is(err, ErrOnboardingStopped) {
			return finish("cancelled", "previous_step_stopped")
		}
		if err != nil {
			return finish("retry", "onboarding_order_unavailable")
		}
		if !ready {
			return s.store.DeferEmailDelivery(ctx, row, now.Add(24*time.Hour), "waiting_for_previous_step")
		}
	}

	settings, err := s.store.GetEmailManagementSettings(ctx)
	if err != nil {
		return finish("retry", "sender_settings_unavailable")
	}
	recipientName := recipientDisplayName(u)
	resolvedSubject := applyEmailVariables(row.Subject, recipientName, settings, now)
	resolvedBody := applyEmailVariables(row.Body, recipientName, settings, now)
	resolvedLabel := applyEmailVariables(row.ActionLabel, recipientName, settings, now)
	plain, body := RenderAnnouncement(resolvedSubject, resolvedBody, resolvedLabel, row.ActionURL, recipientName)
	cleanSubject := strings.NewReplacer("\r", " ", "\n", " ").Replace(resolvedSubject)
	msg := EmailMessage{
		MessageID: row.ID,
		To:        []string{u.Email},
		Subject:   cleanSubject,
		PlainBody: plain,
		HTMLBody:  body,
	}

	if row.Category != "" {
		p, err := s.store.GetEmailPreferences(ctx, u.ID)
		if err != nil {
			return finish("retry", "consent_lookup_unavailable")
		}
		if !EmailCategoryAllowed(p, row.Category) {
			return finish("suppressed", "consent_revoked")
		}
		if row.StepID == "" {
			available, err := s.store.EmailFrequencyAvailable(ctx, u.ID, p.Frequency, now)
			if err != nil {
				return finish("retry", "frequency_lookup_unavailable")
			}
			if !available {
				return finish("suppressed", "frequency_cap")
			}
		} else {
			row.DeliveryMode = p.Frequency
		}
		msg.Marketing = &MarketingRecipient{
			UserID:        u.ID,
			ExpectedEmail: row.Email,
			Category:      row.Category,
			Important:     row.DeliveryMode == "important",
			MonthlyDigest: row.DeliveryMode == "monthly",
		}
	} else {
		if _, err = ValidateEmailManagementSettings(settings); err != nil {
			return finish("failed", "sender_settings_required")
		}
		token, err := s.store.IssueEmailPreferenceToken(ctx, u.ID, u.Email, "preferences")
		if err != nil {
			return finish("retry", "preference_link_unavailable")
		}
		link := settings.ConsoleURL + "/email/preferences?key=" + token
		identity := formatEmailIdentity(settings)
		msg.PlainBody += "\n\n管理邮件偏好：" + link + "\n" + identity
		msg.HTMLBody += "<footer><a href=\"" + html.EscapeString(link) + "\">管理邮件偏好</a><p>" + html.EscapeString(identity) + "</p></footer>"
	}

	prepared, err := s.PrepareEmail(ctx, msg)
	if errors.Is(err, ErrMarketingSuppressed) {
		return finish("suppressed", "consent_or_frequency")
	}
	if err != nil {
		if row.Attempts >= 3 {
			return finish("failed", "preparation_failed")
		}
		return finish("retry", "preparation_unavailable")
	}

	if err = s.store.MarkEmailSending(ctx, row, prepared.ConsentVersion); err != nil {
		if errors.Is(err, ErrEmailQueueConflict) {
			return finish("suppressed", "eligibility_changed_before_send")
		}
		return err
	}

	sendCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err = s.sender.Send(sendCtx, prepared)
	if err == nil {
		return finish("sent", "")
	}
	var smtpErr *textproto.Error
	if errors.As(err, &smtpErr) {
		if smtpErr.Code >= 400 && smtpErr.Code < 500 {
			if row.Attempts < 3 {
				return finish("retry", "smtp_temporary_rejection")
			}
			return finish("failed", "smtp_retry_exhausted")
		}
		if smtpErr.Code >= 500 && smtpErr.Code < 600 {
			return finish("failed", "smtp_rejected")
		}
	}
	return finish("uncertain", "smtp_outcome_unknown_verify_before_retry")
}

// RunTick performs one bounded onboarding reconciliation page (100 users) and dispatches up to 10 due emails.
func (s *Service) RunTick(ctx context.Context) error {
	if !s.senderConfigured || s.store == nil || s.store.DB() == nil {
		return nil
	}
	s.mu.Lock()
	after := s.workerAfter
	s.mu.Unlock()

	if s.directory != nil {
		page, err := s.directory.ListUsersPage(ctx, after, 100)
		if err != nil {
			slog.Error("email onboarding reconciliation failed", "err", err)
		} else {
			for i := range page {
				if enrollErr := s.EnrollEmailOnboarding(ctx, &page[i]); enrollErr != nil {
					slog.Error("email onboarding enrollment failed", "user_id", page[i].ID, "err", enrollErr)
					break
				}
			}
			nextAfter := ""
			if len(page) >= 100 {
				nextAfter = page[len(page)-1].ID
			}
			s.mu.Lock()
			s.workerAfter = nextAfter
			s.mu.Unlock()
		}
	}
	if _, err := s.DispatchBatch(ctx, 10); err != nil {
		slog.Error("email dispatch failed", "err", err)
		return err
	}
	return nil
}

// StartWorker runs the bounded campaign/onboarding background worker until ctx is cancelled.
func (s *Service) StartWorker(ctx context.Context) {
	if !s.workerEnabled || s.store == nil || s.store.DB() == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(s.pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tickCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
				_ = s.RunTick(tickCtx)
				cancel()
			}
		}
	}()
}
