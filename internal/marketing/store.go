package marketing

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const EmailConsentPolicyVersion = "email-preferences-v1"

var (
	ErrStoreNotInitialized         = errors.New("marketing email database is not initialized")
	ErrEmailQueueConflict          = errors.New("email campaign or delivery changed; reload before continuing")
	ErrNoEmailDelivery             = errors.New("no due email delivery")
	ErrOnboardingStopped           = errors.New("previous onboarding step was stopped")
	ErrEmailPreferenceConflict     = errors.New("email preferences changed; reload and try again")
	ErrInvalidEmailPreferenceToken = errors.New("invalid or expired email preference link")
	ErrNotFound                    = gorm.ErrRecordNotFound
)

// Store encapsulates all durable persistence for marketing campaigns, onboarding,
// deliveries, leases, suppressions, management settings, and user preferences.
type Store struct {
	db *gorm.DB
}

// NewStore creates a marketing Store backed by the given GORM handle.
func NewStore(db *gorm.DB) *Store {
	return &Store{db: db}
}

// DB returns the underlying GORM handle.
func (s *Store) DB() *gorm.DB {
	if s == nil {
		return nil
	}
	return s.db
}

// Ping verifies database connectivity.
func (s *Store) Ping(ctx context.Context) error {
	if s == nil || s.db == nil {
		return ErrStoreNotInitialized
	}
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.PingContext(ctx)
}

// AutoMigrate initializes or migrates the marketing email tables.
func (s *Store) AutoMigrate() error {
	if s == nil || s.db == nil {
		return ErrStoreNotInitialized
	}
	return s.db.AutoMigrate(
		&EmailManagementSetting{},
		&EmailPreference{},
		&EmailPreferenceToken{},
		&EmailPreferenceEvent{},
		&EmailCampaign{},
		&EmailOnboardingStep{},
		&EmailDelivery{},
		&EmailRecipientLease{},
		&EmailSuppression{},
	)
}

func ValidateEmailContent(subject, body, label, link string) error {
	if strings.TrimSpace(subject) == "" || len(subject) > 200 || strings.ContainsAny(subject, "\r\n") || strings.TrimSpace(body) == "" || len(body) > 12000 {
		return errors.New("subject (1–200 characters) and plain-text content (up to 12000 bytes) are required")
	}
	if len(label) > 120 || (label == "") != (link == "") {
		return errors.New("action label and URL must be supplied together")
	}
	if link != "" {
		u, err := url.Parse(link)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(link, "\r\n") {
			return errors.New("action URL must be HTTPS")
		}
	}
	return nil
}

func ValidateEmailCampaign(c EmailCampaign) error {
	if c.Kind != "feature" && c.Kind != "app_release" && c.Kind != "announcement" {
		return errors.New("invalid announcement kind")
	}
	if c.Audience != "all" && c.Audience != "free" && c.Audience != "subscriber" && c.Audience != "team" {
		return errors.New("invalid audience")
	}
	if c.DeliveryMode != "important" && c.DeliveryMode != "monthly" {
		return errors.New("invalid delivery mode")
	}
	return ValidateEmailContent(c.Subject, c.Body, c.ActionLabel, c.ActionURL)
}

func ValidateEmailManagementSettings(settings EmailManagementSettings) (EmailManagementSettings, error) {
	settings.CompanyName = strings.TrimSpace(settings.CompanyName)
	settings.PostalAddress = strings.TrimSpace(settings.PostalAddress)
	settings.ContactEmail = strings.TrimSpace(settings.ContactEmail)
	settings.ConsoleURL = strings.TrimRight(strings.TrimSpace(settings.ConsoleURL), "/")
	if settings.CompanyName == "" || len(settings.CompanyName) > 200 {
		return settings, errors.New("company name is required")
	}
	if len(settings.PostalAddress) > 1000 {
		return settings, errors.New("postal address must be at most 1000 characters")
	}
	address, err := mail.ParseAddress(settings.ContactEmail)
	if err != nil || address.Address != settings.ContactEmail || strings.ContainsAny(settings.ContactEmail, "\r\n") {
		return settings, errors.New("valid contact email is required")
	}
	u, err := url.Parse(settings.ConsoleURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return settings, errors.New("console URL must be an HTTPS origin")
	}
	settings.SlackInviteURL = strings.TrimSpace(settings.SlackInviteURL)
	if settings.SlackInviteURL != "" {
		if strings.ContainsAny(settings.SlackInviteURL, "\r\n") {
			return settings, errors.New("Slack invite URL must not contain line breaks")
		}
		su, err := url.Parse(settings.SlackInviteURL)
		host := ""
		if su != nil {
			host = strings.ToLower(su.Hostname())
		}
		if err != nil || su.Scheme != "https" || su.User != nil || (host != "join.slack.com" && !(strings.HasSuffix(host, ".slack.com") && len(host) > len(".slack.com"))) {
			return settings, errors.New("Slack invite URL must be an HTTPS slack.com URL")
		}
	}
	if settings.SlackInviteExpiresAt != nil {
		t := settings.SlackInviteExpiresAt.UTC()
		settings.SlackInviteExpiresAt = &t
	}
	return settings, nil
}

func (s *Store) ListEmailCampaigns(ctx context.Context) ([]EmailCampaign, error) {
	if s == nil || s.db == nil {
		return nil, ErrStoreNotInitialized
	}
	rows := []EmailCampaign{}
	if err := s.db.WithContext(ctx).Order("created_at DESC, id DESC").Limit(100).Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].Status != "queued" {
			continue
		}
		var pending int64
		if err := s.db.WithContext(ctx).Model(&EmailDelivery{}).
			Where("campaign_id = ? AND status IN ?", rows[i].ID, []string{"queued", "retry", "processing", "sending"}).
			Count(&pending).Error; err != nil {
			return nil, err
		}
		if pending == 0 {
			rows[i].Status = "completed"
		}
	}
	return rows, nil
}

func (s *Store) GetEmailCampaign(ctx context.Context, id string) (EmailCampaign, error) {
	var c EmailCampaign
	if s == nil || s.db == nil {
		return c, ErrStoreNotInitialized
	}
	err := s.db.WithContext(ctx).First(&c, "id = ?", id).Error
	return c, err
}

func (s *Store) CreateEmailCampaign(ctx context.Context, c EmailCampaign, actor string) (EmailCampaign, error) {
	if err := ValidateEmailCampaign(c); err != nil {
		return c, err
	}
	if s == nil || s.db == nil {
		return c, ErrStoreNotInitialized
	}
	now := time.Now().UTC()
	c.ID = uuid.NewString()
	c.Version = 1
	c.Status = "draft"
	c.CreatedBy = actor
	c.CreatedAt = now
	c.UpdatedAt = now
	return c, s.db.WithContext(ctx).Create(&c).Error
}

func (s *Store) SaveEmailCampaign(ctx context.Context, c EmailCampaign) error {
	if err := ValidateEmailCampaign(c); err != nil {
		return err
	}
	if s == nil || s.db == nil {
		return ErrStoreNotInitialized
	}
	result := s.db.WithContext(ctx).Model(&EmailCampaign{}).
		Where("id = ? AND version = ? AND status = ?", c.ID, c.Version, "draft").
		Updates(map[string]any{
			"kind":          c.Kind,
			"subject":       c.Subject,
			"body":          c.Body,
			"action_label":  c.ActionLabel,
			"action_url":    c.ActionURL,
			"audience":      c.Audience,
			"delivery_mode": c.DeliveryMode,
			"version":       c.Version + 1,
			"updated_at":    time.Now().UTC(),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrEmailQueueConflict
	}
	return nil
}

func (s *Store) QueueEmailCampaign(ctx context.Context, c EmailCampaign, deliveries []EmailDelivery) error {
	if s == nil || s.db == nil {
		return ErrStoreNotInitialized
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&EmailCampaign{}).
			Where("id = ? AND version = ? AND status = ?", c.ID, c.Version, "draft").
			Updates(map[string]any{
				"status":     "queued",
				"version":    c.Version + 1,
				"updated_at": time.Now().UTC(),
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrEmailQueueConflict
		}
		if len(deliveries) > 0 {
			return tx.CreateInBatches(&deliveries, 100).Error
		}
		return nil
	})
}

func (s *Store) CancelEmailCampaign(ctx context.Context, id string) error {
	if s == nil || s.db == nil {
		return ErrStoreNotInitialized
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&EmailCampaign{}).
			Where("id = ? AND status IN ?", id, []string{"draft", "queued"}).
			Updates(map[string]any{
				"status":     "cancelled",
				"version":    gorm.Expr("version + 1"),
				"updated_at": time.Now().UTC(),
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrEmailQueueConflict
		}
		return tx.Model(&EmailDelivery{}).
			Where("campaign_id = ? AND status IN ?", id, []string{"queued", "retry", "processing"}).
			Updates(map[string]any{"status": "cancelled", "updated_at": time.Now().UTC()}).Error
	})
}

func (s *Store) EmailDeliveryStats(ctx context.Context, campaignID string) (map[string]int64, error) {
	if s == nil || s.db == nil {
		return nil, ErrStoreNotInitialized
	}
	type countRow struct {
		Status string
		Count  int64
	}
	rows := []countRow{}
	q := s.db.WithContext(ctx).Model(&EmailDelivery{})
	if campaignID != "" {
		q = q.Where("campaign_id = ?", campaignID)
	}
	err := q.Select("status, count(*) AS count").Group("status").Scan(&rows).Error
	result := map[string]int64{}
	for _, r := range rows {
		result[r.Status] = r.Count
	}
	return result, err
}

func (s *Store) ListEmailDeliveries(ctx context.Context, campaignID string) ([]EmailDelivery, error) {
	if s == nil || s.db == nil {
		return nil, ErrStoreNotInitialized
	}
	rows := []EmailDelivery{}
	q := s.db.WithContext(ctx)
	if campaignID != "" {
		q = q.Where("campaign_id = ?", campaignID)
	}
	err := q.Order("created_at DESC, id DESC").Limit(100).Find(&rows).Error
	return rows, err
}

// DefaultOnboardingSteps returns the built-in bilingual onboarding step presets.
func DefaultOnboardingSteps(now time.Time) []EmailOnboardingStep {
	return []EmailOnboardingStep{
		{
			ID:      "hello",
			Version: 1,
			Enabled: true,
			Subject: "欢迎加入 XConnect，你的账户已就绪",
			Body: `你好 {{name}}，

欢迎加入 XWorkmate · XConnect！你的账户已经就绪，三步即可开始：

1. 登录账户：https://xconnect.svc.plus/login
2. 下载客户端：
   - Android（Google Play 公测）：https://play.google.com/apps/testing/plus.svc.xconnect
   - iOS / macOS（TestFlight 公测）：https://testflight.apple.com/join/5gPuRsBr
   - Windows（Microsoft Store）：https://apps.microsoft.com/detail/9mx4zclgfk5h
3. 在客户端中登录同一账户，选择可用入口并连接。

更喜欢自己掌控线路？我们推荐「自建优先」：一台 VPS、只开放 TCP 443，一条命令即可部署通用 / 低延迟 / 加密三条线路，接下来的邮件会附上完整步骤。

需要帮助：
- Slack 社区：{{slack_url}}
- 支持邮箱：support@xworktech.com

XWorkmate 团队`,
			ActionLabel: "打开控制台",
			ActionURL:   "https://xconnect.svc.plus/panel",
			SubjectEn:   "Welcome to XConnect — your account is ready",
			BodyEn: `Hi {{name}},

Welcome to XWorkmate · XConnect! Your account is ready. Get started in three steps:

1. Sign in: https://xconnect.svc.plus/login
2. Download the app:
   - Android (Google Play beta): https://play.google.com/apps/testing/plus.svc.xconnect
   - iOS / macOS (TestFlight beta): https://testflight.apple.com/join/5gPuRsBr
   - Windows (Microsoft Store): https://apps.microsoft.com/detail/9mx4zclgfk5h
3. Sign in to the app with the same account, pick an available entry and connect.

Prefer to run your own line? We recommend self-hosting first: one VPS, only TCP 443 open, and a single command deploys three lines (General / Low-latency / Encrypted). Our next email walks you through it.

Need help?
- Slack community: {{slack_url}}
- Support: support@xworktech.com

The XWorkmate team`,
			ActionLabelEn:       "Open console",
			DelayHours:          0,
			MaxAgeHours:         24,
			SkipPaidSubscribers: false,
			ActivatedAt:         now,
			UpdatedAt:           now,
		},
		{
			ID:      "first_steps",
			Version: 1,
			Enabled: true,
			Subject: "上手与排查：XConnect 客户端核心用法与 3 步自检",
			Body: `{{name}}，你好：

用 ChatGPT、Gemini、Claude 做开发和调研，稳定连接最关键。下面直接用 XConnect 客户端自带功能，2 分钟完成上手与排障：

【一、XConnect 客户端核心上手】
1. 登录与选线：打开 XConnect，在「连接器」登录本账号同步节点（或点右上角「+」本地导入 / 扫码），返回首页选定节点启动连接（首次需允许系统安全隧道授权）。
2. 流量方式（设置 → 路由）：默认「智能路由」（国内域名与局域网直连，海外经节点）；如遇部分海外应用未走隧道，可切换「全局代理」，下次连接生效。
3. 加密 DNS（设置 → DNS）：默认已开启 DoH 与「隧道 DNS 走代理」；如调整设置，断开重连隧道即可生效。

【二、连接异常？App 内 3 步自检】
1. 网络自诊断（设置 → 诊断 → 开始诊断）：实时查看延迟、丢包与「本设备 → 路由器 → 节点」分段结果（基于本地 TCP 探测，仅保存在本机），自动识别其他 VPN / 游戏加速器冲突。
2. 冲突检测与一键修复（设置 → 修复）：自动扫描 VPN / DNS 冲突，支持一键「清理 DNS 缓存」与重置隧道。
3. 同步与额度检查：若节点不可用，先看首页顶部「铃铛」额度/到期提醒，或在「连接器」点「立即同步」；需排查出口环境可用「设置 → 系统设置 → 应用隐私检查」。

【三、常用入口与扩展向导（链接直达）】
- 全平台客户端下载：https://xconnect.svc.plus/download?product=xconnect
- 控制台与节点 / 订阅管理：https://xconnect.svc.plus/panel
- Windows DNS 清理与修复（解决运营商缓存导致海外域名无法解析）：https://github.com/ai-workspace-services/knowledge/blob/main/docs/reference/xconnect-guides/dns-cache-cleanup-and-fix-windows.md
- CN 环境海外软件安装与全平台 DNS 向导总览（Win / Mac / Linux / 龙芯 / iOS / Android）：https://github.com/ai-workspace-services/knowledge/blob/main/docs/reference/xconnect-guides/README.md
- 单台 VPS 443 端口一键自建脚本（Fluxgate-443）：https://github.com/ai-workspace-xstream/Xray-examples/tree/main/Fluxgate-443

需要帮助：
- Slack 支持社区：{{slack_url}}
- 支持邮箱：support@xworktech.com

XConnect 团队`,
			ActionLabel: "打开控制台与节点",
			ActionURL:   "https://xconnect.svc.plus/panel",
			SubjectEn:   "Getting started: XConnect app essentials & 3-step self-check",
			BodyEn: `Hi {{name}},

When you rely on ChatGPT, Gemini or Claude for development and research, a reliable connection matters most. Use XConnect's built-in tools to get started and troubleshoot in 2 minutes:

[1. XConnect App Essentials]
1. Sign in & connect: open XConnect, sign in under Connector to sync your nodes (or tap "+" to import a local link / QR code), select a node on Home and start the secure tunnel (approve the OS tunnel prompt on first run).
2. Traffic routing (Settings -> Routing): defaults to Smart Routing (local network & CN domains direct, global traffic via tunnel). Switch to Global Proxy if an app bypasses the tunnel (applies on next connection).
3. Encrypted DNS (Settings -> DNS): DoH and Tunnel DNS via Proxy are enabled by default; reconnect the tunnel after any change.

[2. Connection Issues? 3-Step In-App Self-Check]
1. Network Diagnostics (Settings -> Diagnostics -> Start): view live latency, packet loss and segment breakdown (this device -> router -> node; local TCP probes only, stored on device), and detect conflicts with other VPNs or game boosters.
2. Conflict Check & One-Tap Repair (Settings -> Repair): scan for VPN/DNS conflicts, flush DNS cache or reset the tunnel.
3. Sync & Quota Check: check the top bell icon for quota/expiry alerts or tap Sync Now in Connector; use Settings -> System -> App Privacy Check to inspect exit IP and system settings.

[3. Quick Links & Extended Guides]
- Download XConnect (all platforms): https://xconnect.svc.plus/download?product=xconnect
- Console, nodes & subscription: https://xconnect.svc.plus/panel
- Windows DNS cache cleanup & fix: https://github.com/ai-workspace-services/knowledge/blob/main/docs/reference/xconnect-guides/dns-cache-cleanup-and-fix-windows.md
- CN overseas app install & all-platform DNS guides (Win / Mac / Linux / LoongArch / iOS / Android): https://github.com/ai-workspace-services/knowledge/blob/main/docs/reference/xconnect-guides/README.md
- Single-VPS port 443 self-hosting script (Fluxgate-443): https://github.com/ai-workspace-xstream/Xray-examples/tree/main/Fluxgate-443

Need help?
- Slack community: {{slack_url}}
- Support email: support@xworktech.com

The XConnect team`,
			ActionLabelEn:       "Open console & nodes",
			DelayHours:          24,
			MaxAgeHours:         72,
			SkipPaidSubscribers: true,
			ActivatedAt:         now,
			UpdatedAt:           now,
		},
		{
			ID:      "discover_more",
			Version: 1,
			Enabled: true,
			Subject: "新用户首周专享：Plus 年付 8 折 + 好友推荐奖励",
			Body: `你好 {{name}}，

感谢这几天对 XConnect 的体验。注册首周内，你可以享受：

一、Plus 年订阅 8 折
在订阅页选择 Plus 年付即可享受新用户 8 折优惠：
https://xconnect.svc.plus/panel/subscription

二、好友推荐活动
1. 打开推荐页获取你的专属邀请链接：https://xconnect.svc.plus/referral
2. 分享给好友，好友通过链接注册；
3. 好友完成首单后，你获得订单金额 10% 现金返现；好友首次选择年付，额外获得 +30 天订阅延期。
（退款、拒付或违规订单不计入奖励，详见推荐页活动规则。）

连接遇到问题？先切换网络或线路模式重试，仍未解决请联系我们：
- Slack 社区：{{slack_url}}
- 支持邮箱：support@xworktech.com`,
			ActionLabel: "查看 Plus 年付优惠",
			ActionURL:   "https://xconnect.svc.plus/panel/subscription",
			SubjectEn:   "First-week offer: 20% off Plus annual + referral rewards",
			BodyEn: `Hi {{name}},

Thanks for trying XConnect. During your first week you can enjoy:

1) 20% off the Plus annual plan
Choose Plus annual on the subscription page to get the new-user 20% discount:
https://xconnect.svc.plus/panel/subscription

2) Referral rewards
1. Open the referral page to get your invite link: https://xconnect.svc.plus/referral
2. Share it — your friend signs up through the link;
3. When your friend completes their first order you get 10% cash back; if their first plan is annual, you also get an extra 30 days of subscription.
(Refunded, charged-back or fraudulent orders are not eligible. See the referral page for full rules.)

Connection issues? Try another network or line mode first. Still stuck? Reach us:
- Slack community: {{slack_url}}
- Support: support@xworktech.com`,
			ActionLabelEn:       "See Plus annual offer",
			DelayHours:          72,
			MaxAgeHours:         168,
			SkipPaidSubscribers: true,
			ActivatedAt:         now,
			UpdatedAt:           now,
		},
	}
}

func defaultOnboardingSteps(now time.Time) []EmailOnboardingStep {
	return DefaultOnboardingSteps(now)
}

// ListOnboardingStepsReadOnly returns persisted onboarding steps merged in memory with defaults without writing.
func (s *Store) ListOnboardingStepsReadOnly(ctx context.Context) ([]EmailOnboardingStep, error) {
	if s == nil || s.db == nil {
		return nil, ErrStoreNotInitialized
	}
	rows := []EmailOnboardingStep{}
	if err := s.db.WithContext(ctx).Order("delay_hours ASC, id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	existing := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		existing[r.ID] = struct{}{}
	}
	for _, def := range defaultOnboardingSteps(time.Now().UTC()) {
		if _, ok := existing[def.ID]; !ok {
			rows = append(rows, def)
		}
	}
	return rows, nil
}

// ListOnboardingSteps queries existing onboarding steps first and inserts only missing defaults.
// When all default steps already exist, it performs zero write statements.
func (s *Store) ListOnboardingSteps(ctx context.Context) ([]EmailOnboardingStep, error) {
	if s == nil || s.db == nil {
		return nil, ErrStoreNotInitialized
	}
	rows := []EmailOnboardingStep{}
	if err := s.db.WithContext(ctx).Order("delay_hours ASC, id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	existing := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		existing[r.ID] = struct{}{}
	}
	defaults := defaultOnboardingSteps(time.Now().UTC())
	inserted := false
	for i := range defaults {
		if _, ok := existing[defaults[i].ID]; ok {
			continue
		}
		if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&defaults[i]).Error; err == nil {
			inserted = true
		}
	}
	if !inserted {
		return rows, nil
	}
	rows = []EmailOnboardingStep{}
	err := s.db.WithContext(ctx).Order("delay_hours ASC, id ASC").Find(&rows).Error
	return rows, err
}

// ValidateOnboardingStep validates onboarding step scheduling, audience skip rules, and bilingual fields.
func ValidateOnboardingStep(step EmailOnboardingStep) error {
	if step.ID != "hello" && step.ID != "first_steps" && step.ID != "discover_more" {
		return errors.New("invalid onboarding step")
	}
	if step.DelayHours < 0 || step.DelayHours > 720 || (step.ID == "hello" && step.DelayHours != 0) || (step.ID != "hello" && step.DelayHours < 24) {
		return errors.New("Hello is immediate; tutorial delay must be 24–720 hours")
	}
	if step.MaxAgeHours != 0 && (step.MaxAgeHours <= step.DelayHours || step.MaxAgeHours > 720) {
		return errors.New("maxAgeHours must be 0 or greater than delayHours and at most 720")
	}
	if step.ID == "discover_more" && !step.SkipPaidSubscribers {
		return errors.New("discover_more must skip paid subscribers")
	}
	if err := ValidateEmailContent(step.Subject, step.Body, step.ActionLabel, step.ActionURL); err != nil {
		return err
	}
	hasSubjectEn := strings.TrimSpace(step.SubjectEn) != ""
	hasBodyEn := strings.TrimSpace(step.BodyEn) != ""
	if (step.SubjectEn != "" && !hasSubjectEn) || (step.BodyEn != "" && !hasBodyEn) || (hasSubjectEn != hasBodyEn) {
		return errors.New("subjectEn and bodyEn must either both be empty or both be non-empty")
	}
	if len(step.SubjectEn) > 200 || strings.ContainsAny(step.SubjectEn, "\r\n") {
		return errors.New("English subject must be at most 200 bytes without line breaks")
	}
	if len(step.BodyEn) > 12000 {
		return errors.New("English body must be at most 12000 bytes")
	}
	if len(step.ActionLabelEn) > 120 || (step.ActionLabelEn != "" && strings.TrimSpace(step.ActionLabelEn) == "") {
		return errors.New("English action label must be at most 120 bytes")
	}
	if step.ActionLabelEn != "" && step.ActionURL == "" {
		return errors.New("actionLabelEn requires actionUrl")
	}
	return nil
}

func (s *Store) SaveOnboardingStep(ctx context.Context, step EmailOnboardingStep, actor string) error {
	if err := ValidateOnboardingStep(step); err != nil {
		return err
	}
	if s == nil || s.db == nil {
		return ErrStoreNotInitialized
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var old EmailOnboardingStep
		err := tx.First(&old, "id = ?", step.ID).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && old.Version != step.Version {
			return ErrEmailQueueConflict
		}
		now := time.Now().UTC()
		step.UpdatedAt = now
		step.UpdatedBy = actor
		step.ActivatedAt = old.ActivatedAt
		if step.Enabled && (!old.Enabled || step.ActivatedAt.IsZero()) {
			step.ActivatedAt = now
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if step.Version != 0 {
				return ErrEmailQueueConflict
			}
			step.Version = 1
			result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&step)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return ErrEmailQueueConflict
			}
			return nil
		}
		result := tx.Model(&EmailOnboardingStep{}).
			Where("id = ? AND version = ?", step.ID, step.Version).
			Updates(map[string]any{
				"version":               step.Version + 1,
				"enabled":               step.Enabled,
				"subject":               step.Subject,
				"body":                  step.Body,
				"action_label":          step.ActionLabel,
				"action_url":            step.ActionURL,
				"subject_en":            step.SubjectEn,
				"body_en":               step.BodyEn,
				"action_label_en":       step.ActionLabelEn,
				"delay_hours":           step.DelayHours,
				"max_age_hours":         step.MaxAgeHours,
				"skip_paid_subscribers": step.SkipPaidSubscribers,
				"activated_at":          step.ActivatedAt,
				"updated_by":            actor,
				"updated_at":            now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrEmailQueueConflict
		}
		return nil
	})
}

func (s *Store) InsertEmailDeliveries(ctx context.Context, rows []EmailDelivery) error {
	_, err := s.InsertEmailDeliveriesCount(ctx, rows)
	return err
}

func (s *Store) InsertEmailDeliveriesCount(ctx context.Context, rows []EmailDelivery) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	if s == nil || s.db == nil {
		return 0, ErrStoreNotInitialized
	}
	var inserted int64
	for start := 0; start < len(rows); start += 100 {
		end := start + 100
		if end > len(rows) {
			end = len(rows)
		}
		batch := rows[start:end]
		result := s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&batch)
		if result.Error != nil {
			return int(inserted), result.Error
		}
		inserted += result.RowsAffected
	}
	return int(inserted), nil
}

func (s *Store) OnboardingDeliveryExists(ctx context.Context, stepID, userID string) (bool, error) {
	if s == nil || s.db == nil {
		return false, ErrStoreNotInitialized
	}
	var n int64
	err := s.db.WithContext(ctx).Model(&EmailDelivery{}).
		Where("campaign_id = ? AND step_id = ? AND user_id = ?", "", stepID, userID).
		Count(&n).Error
	return n > 0, err
}

func (s *Store) EmailSuppressed(ctx context.Context, email string) (bool, error) {
	if s == nil || s.db == nil {
		return false, ErrStoreNotInitialized
	}
	var n int64
	err := s.db.WithContext(ctx).Model(&EmailSuppression{}).
		Where("email = ?", strings.ToLower(strings.TrimSpace(email))).
		Count(&n).Error
	return n > 0, err
}

func (s *Store) PutEmailSuppression(ctx context.Context, email, reason, actor string) error {
	if s == nil || s.db == nil {
		return ErrStoreNotInitialized
	}
	row := EmailSuppression{
		Email:     strings.ToLower(strings.TrimSpace(email)),
		Reason:    reason,
		UpdatedBy: actor,
		CreatedAt: time.Now().UTC(),
	}
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error
}

func (s *Store) ListEmailSuppressions(ctx context.Context) ([]EmailSuppression, error) {
	if s == nil || s.db == nil {
		return nil, ErrStoreNotInitialized
	}
	rows := []EmailSuppression{}
	err := s.db.WithContext(ctx).Order("created_at DESC").Limit(100).Find(&rows).Error
	return rows, err
}

func (s *Store) EmailFrequencyAvailable(ctx context.Context, userID, frequency string, now time.Time) (bool, error) {
	if s == nil || s.db == nil {
		return false, ErrStoreNotInitialized
	}
	var week, month, uncertain int64
	query := func() *gorm.DB {
		return s.db.WithContext(ctx).Model(&EmailDelivery{}).Where("user_id = ? AND category <> ''", userID)
	}
	if err := query().Where("status = ?", "uncertain").Count(&uncertain).Error; err != nil {
		return false, err
	}
	if uncertain > 0 {
		return false, nil
	}
	if err := query().Where("status = ? AND sent_at >= ?", "sent", now.Add(-7*24*time.Hour)).Count(&week).Error; err != nil {
		return false, err
	}
	if err := query().Where("status = ? AND sent_at >= ?", "sent", now.Add(-30*24*time.Hour)).Count(&month).Error; err != nil {
		return false, err
	}
	if week >= 1 || month >= 3 {
		return false, nil
	}
	if frequency == "monthly" {
		var calendarMonth int64
		start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		if err := query().Where("status = ? AND sent_at >= ?", "sent", start).Count(&calendarMonth).Error; err != nil {
			return false, err
		}
		if calendarMonth > 0 {
			return false, nil
		}
	}
	return true, nil
}

// ClaimEmailDelivery acquires a durable per-recipient lease for one due queued/retry delivery.
func (s *Store) ClaimEmailDelivery(ctx context.Context, now time.Time) (EmailDelivery, error) {
	var result EmailDelivery
	if s == nil || s.db == nil {
		return result, ErrStoreNotInitialized
	}
	if err := s.db.WithContext(ctx).Model(&EmailDelivery{}).
		Where("status = ? AND lease_until < ?", "sending", now).
		Updates(map[string]any{
			"status":     "uncertain",
			"last_error": "delivery outcome unknown; verify before retry",
			"updated_at": now,
		}).Error; err != nil {
		return result, err
	}
	if err := s.db.WithContext(ctx).Model(&EmailDelivery{}).
		Where("status = ? AND lease_until < ?", "processing", now).
		Updates(map[string]any{
			"status":     "retry",
			"due_at":     now,
			"updated_at": now,
		}).Error; err != nil {
		return result, err
	}
	var candidates []EmailDelivery
	if err := s.db.WithContext(ctx).
		Where("status IN ? AND due_at <= ?", []string{"queued", "retry"}, now).
		Order("due_at ASC, id ASC").
		Limit(30).
		Find(&candidates).Error; err != nil {
		return result, err
	}
	for _, candidate := range candidates {
		token := uuid.NewString()
		until := now.Add(2 * time.Minute)
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			lease := EmailRecipientLease{UserID: candidate.UserID, Token: token, ExpiresAt: until}
			acquired := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "user_id"}},
				DoUpdates: clause.Assignments(map[string]any{"token": token, "expires_at": until}),
				Where:     clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "email_recipient_leases.expires_at < ?", Vars: []any{now}}}},
			}).Create(&lease)
			if acquired.Error != nil {
				return acquired.Error
			}
			if acquired.RowsAffected != 1 {
				return ErrEmailQueueConflict
			}
			claimed := tx.Model(&EmailDelivery{}).
				Where("id = ? AND status IN ? AND due_at <= ?", candidate.ID, []string{"queued", "retry"}, now).
				Updates(map[string]any{
					"status":      "processing",
					"lease_token": token,
					"lease_until": until,
					"attempts":    gorm.Expr("attempts + 1"),
					"updated_at":  now,
				})
			if claimed.Error != nil {
				return claimed.Error
			}
			if claimed.RowsAffected != 1 {
				return ErrEmailQueueConflict
			}
			candidate.LeaseToken = token
			candidate.LeaseUntil = &until
			candidate.Attempts++
			candidate.Status = "processing"
			result = candidate
			return nil
		})
		if err == nil {
			return result, nil
		}
		if !errors.Is(err, ErrEmailQueueConflict) {
			return result, err
		}
	}
	return result, ErrNoEmailDelivery
}

func (s *Store) MarkEmailSending(ctx context.Context, row EmailDelivery, consentVersion ...uint64) error {
	if s == nil || s.db == nil {
		return ErrStoreNotInitialized
	}
	query := s.db.WithContext(ctx).Model(&EmailDelivery{}).
		Where("id = ? AND status = ? AND lease_token = ? AND lease_until > ?", row.ID, "processing", row.LeaseToken, time.Now().UTC()).
		Where("NOT EXISTS (SELECT 1 FROM email_suppressions WHERE email = ?)", row.Email)
	if row.StepID != "" {
		query = query.Where("EXISTS (SELECT 1 FROM email_onboarding_steps WHERE id = ? AND enabled = ? AND activated_at <= ?)", row.StepID, true, row.CreatedAt)
	}
	if row.Category != "" && len(consentVersion) > 0 {
		column := map[string]string{
			"productUpdates": "product_updates",
			"tutorials":      "tutorials",
			"offers":         "offers",
		}[row.Category]
		if column == "" {
			return ErrEmailQueueConflict
		}
		query = query.Where("EXISTS (SELECT 1 FROM email_preferences WHERE user_id = ? AND version = ? AND "+column+" = ?)", row.UserID, consentVersion[0], true)
	}
	result := query.Updates(map[string]any{"status": "sending", "updated_at": time.Now().UTC()})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrEmailQueueConflict
	}
	return nil
}

func (s *Store) FinishEmailDelivery(ctx context.Context, row EmailDelivery, status, reason string, due time.Time) error {
	if s == nil || s.db == nil {
		return ErrStoreNotInitialized
	}
	now := time.Now().UTC()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		updates := map[string]any{
			"status":      status,
			"last_error":  reason,
			"lease_token": "",
			"lease_until": nil,
			"updated_at":  now,
		}
		if status == "sent" {
			updates["sent_at"] = now
		}
		if status == "retry" {
			updates["due_at"] = due
		}
		result := tx.Model(&EmailDelivery{}).
			Where("id = ? AND lease_token = ? AND status IN ?", row.ID, row.LeaseToken, []string{"processing", "sending"}).
			Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if err := tx.Where("user_id = ? AND token = ?", row.UserID, row.LeaseToken).Delete(&EmailRecipientLease{}).Error; err != nil {
			return err
		}
		if result.RowsAffected != 1 {
			return ErrEmailQueueConflict
		}
		return nil
	})
}

func (s *Store) RetryEmailDelivery(ctx context.Context, id string, ackUnknown bool) error {
	if s == nil || s.db == nil {
		return ErrStoreNotInitialized
	}
	var delivery EmailDelivery
	if err := s.db.WithContext(ctx).First(&delivery, "id = ?", id).Error; err != nil {
		return err
	}
	if delivery.CampaignID != "" {
		var campaign EmailCampaign
		if err := s.db.WithContext(ctx).First(&campaign, "id = ?", delivery.CampaignID).Error; err != nil {
			return err
		}
		if campaign.Status == "cancelled" {
			return ErrEmailQueueConflict
		}
	}
	statuses := []string{"failed"}
	if ackUnknown {
		statuses = append(statuses, "uncertain")
	}
	now := time.Now().UTC()
	result := s.db.WithContext(ctx).Model(&EmailDelivery{}).
		Where("id = ? AND status IN ?", id, statuses).
		Updates(map[string]any{
			"status":     "retry",
			"due_at":     now,
			"attempts":   0,
			"last_error": "",
			"updated_at": now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrEmailQueueConflict
	}
	return nil
}

func (s *Store) DeferEmailDelivery(ctx context.Context, row EmailDelivery, due time.Time, reason string) error {
	if s == nil || s.db == nil {
		return ErrStoreNotInitialized
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&EmailDelivery{}).
			Where("id = ? AND status = ? AND lease_token = ?", row.ID, "processing", row.LeaseToken).
			Updates(map[string]any{
				"status":      "retry",
				"due_at":      due,
				"attempts":    gorm.Expr("attempts - 1"),
				"last_error":  reason,
				"lease_token": "",
				"lease_until": nil,
				"updated_at":  time.Now().UTC(),
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrEmailQueueConflict
		}
		return tx.Where("user_id = ? AND token = ?", row.UserID, row.LeaseToken).Delete(&EmailRecipientLease{}).Error
	})
}

func (s *Store) OnboardingPredecessorSent(ctx context.Context, row EmailDelivery) (bool, error) {
	previous := ""
	if row.StepID == "first_steps" {
		previous = "hello"
	}
	if previous == "" {
		return true, nil
	}
	if s == nil || s.db == nil {
		return false, ErrStoreNotInitialized
	}
	var prior EmailDelivery
	err := s.db.WithContext(ctx).First(&prior, "user_id = ? AND step_id = ? AND campaign_id = ?", row.UserID, previous, "").Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return true, nil
	}
	if err == nil && (prior.Status == "suppressed" || prior.Status == "cancelled") {
		return false, ErrOnboardingStopped
	}
	return prior.Status == "sent", err
}

func (s *Store) ConfirmEmailAcceptance(ctx context.Context, id string) error {
	if s == nil || s.db == nil {
		return ErrStoreNotInitialized
	}
	now := time.Now().UTC()
	result := s.db.WithContext(ctx).Model(&EmailDelivery{}).
		Where("id = ? AND status = ?", id, "uncertain").
		Updates(map[string]any{
			"status":      "sent",
			"sent_at":     now,
			"last_error":  "smtp_acceptance_confirmed_by_root",
			"lease_token": "",
			"lease_until": nil,
			"updated_at":  now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrEmailQueueConflict
	}
	return nil
}

func (s *Store) GetEmailManagementSettings(ctx context.Context) (EmailManagementSettings, error) {
	if s == nil || s.db == nil {
		return EmailManagementSettings{}, ErrStoreNotInitialized
	}
	var row EmailManagementSetting
	err := s.db.WithContext(ctx).First(&row, "id = ?", "default").Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return EmailManagementSettings{}, nil
	}
	return EmailManagementSettings{
		Version:              row.Version,
		CompanyName:          row.CompanyName,
		PostalAddress:        row.PostalAddress,
		ContactEmail:         row.ContactEmail,
		ConsoleURL:           row.ConsoleURL,
		SlackInviteURL:       row.SlackInviteURL,
		SlackInviteExpiresAt: row.SlackInviteExpiresAt,
	}, err
}

func (s *Store) SaveEmailManagementSettings(ctx context.Context, settings EmailManagementSettings, actor string) (EmailManagementSettings, error) {
	settings, err := ValidateEmailManagementSettings(settings)
	if err != nil {
		return settings, err
	}
	if s == nil || s.db == nil {
		return settings, ErrStoreNotInitialized
	}
	row := EmailManagementSetting{
		ID:                   "default",
		Version:              settings.Version + 1,
		CompanyName:          settings.CompanyName,
		PostalAddress:        settings.PostalAddress,
		ContactEmail:         settings.ContactEmail,
		ConsoleURL:           settings.ConsoleURL,
		SlackInviteURL:       settings.SlackInviteURL,
		SlackInviteExpiresAt: settings.SlackInviteExpiresAt,
		UpdatedBy:            actor,
		UpdatedAt:            time.Now().UTC(),
	}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if settings.Version == 0 {
			result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return ErrEmailPreferenceConflict
			}
			return nil
		}
		result := tx.Model(&EmailManagementSetting{}).
			Where("id = ? AND version = ?", "default", settings.Version).
			Updates(map[string]any{
				"version":                 row.Version,
				"company_name":            row.CompanyName,
				"postal_address":          row.PostalAddress,
				"contact_email":           row.ContactEmail,
				"console_url":             row.ConsoleURL,
				"slack_invite_url":        row.SlackInviteURL,
				"slack_invite_expires_at": row.SlackInviteExpiresAt,
				"updated_by":              actor,
				"updated_at":              row.UpdatedAt,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrEmailPreferenceConflict
		}
		return nil
	})
	if err == nil {
		settings.Version = row.Version
	}
	return settings, err
}

func (s *Store) GetEmailPreferences(ctx context.Context, userID string) (EmailPreferences, error) {
	if s == nil || s.db == nil {
		return EmailPreferences{}, ErrStoreNotInitialized
	}
	var row EmailPreference
	err := s.db.WithContext(ctx).First(&row, "user_id = ?", userID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return EmailPreferences{Frequency: "monthly"}, nil
	}
	return EmailPreferences{
		ProductUpdates: row.ProductUpdates,
		Tutorials:      row.Tutorials,
		Offers:         row.Offers,
		Frequency:      row.Frequency,
		Version:        row.Version,
	}, err
}

func (s *Store) SaveEmailPreferences(ctx context.Context, userID string, p EmailPreferences, source string) (EmailPreferences, error) {
	if p.Frequency != "monthly" && p.Frequency != "important" {
		return p, errors.New("invalid email frequency")
	}
	if s == nil || s.db == nil {
		return p, ErrStoreNotInitialized
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row := EmailPreference{
			UserID:         userID,
			ProductUpdates: p.ProductUpdates,
			Tutorials:      p.Tutorials,
			Offers:         p.Offers,
			Frequency:      p.Frequency,
			Version:        p.Version + 1,
			UpdatedAt:      time.Now().UTC(),
		}
		var result *gorm.DB
		if p.Version == 0 {
			result = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
		} else {
			result = tx.Model(&EmailPreference{}).
				Where("user_id = ? AND version = ?", userID, p.Version).
				Updates(map[string]any{
					"product_updates": p.ProductUpdates,
					"tutorials":       p.Tutorials,
					"offers":          p.Offers,
					"frequency":       p.Frequency,
					"version":         row.Version,
					"updated_at":      row.UpdatedAt,
				})
		}
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrEmailPreferenceConflict
		}
		p.Version = row.Version
		raw, _ := json.Marshal(p)
		return tx.Create(&EmailPreferenceEvent{
			ID:            uuid.NewString(),
			UserID:        userID,
			Source:        source,
			PolicyVersion: EmailConsentPolicyVersion,
			Preferences:   string(raw),
			CreatedAt:     row.UpdatedAt,
		}).Error
	})
	return p, err
}

func (s *Store) UnsubscribeEmail(ctx context.Context, userID, source string) error {
	if s == nil || s.db == nil {
		return ErrStoreNotInitialized
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		row := EmailPreference{UserID: userID, Frequency: "monthly", Version: 1, UpdatedAt: now}
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "user_id"}},
			DoUpdates: clause.Assignments(map[string]any{
				"product_updates": false,
				"tutorials":       false,
				"offers":          false,
				"version":         gorm.Expr("email_preferences.version + 1"),
				"updated_at":      now,
			}),
		}).Create(&row).Error; err != nil {
			return err
		}
		return tx.Create(&EmailPreferenceEvent{
			ID:            uuid.NewString(),
			UserID:        userID,
			Source:        source,
			PolicyVersion: EmailConsentPolicyVersion,
			Preferences:   `{"productUpdates":false,"tutorials":false,"offers":false}`,
			CreatedAt:     now,
		}).Error
	})
}

func hashEmailToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Store) IssueEmailPreferenceToken(ctx context.Context, userID, email, purpose string) (string, error) {
	if purpose != "preferences" && purpose != "unsubscribe" {
		return "", ErrInvalidEmailPreferenceToken
	}
	if s == nil || s.db == nil {
		return "", ErrStoreNotInitialized
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	ttl := 30 * 24 * time.Hour
	if purpose == "unsubscribe" {
		ttl = 180 * 24 * time.Hour
	}
	row := EmailPreferenceToken{
		Hash:      hashEmailToken(token),
		UserID:    userID,
		Email:     strings.ToLower(strings.TrimSpace(email)),
		Purpose:   purpose,
		ExpiresAt: time.Now().UTC().Add(ttl),
	}
	return token, s.db.WithContext(ctx).Create(&row).Error
}

func (s *Store) ResolveEmailPreferenceToken(ctx context.Context, token, purpose string) (EmailPreferenceToken, error) {
	var row EmailPreferenceToken
	if len(token) != 43 {
		return row, ErrInvalidEmailPreferenceToken
	}
	if s == nil || s.db == nil {
		return row, ErrStoreNotInitialized
	}
	err := s.db.WithContext(ctx).First(&row, "hash = ? AND purpose = ? AND expires_at > ?", hashEmailToken(token), purpose, time.Now().UTC()).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return row, ErrInvalidEmailPreferenceToken
	}
	return row, err
}

func EmailCategoryAllowed(p EmailPreferences, category string) bool {
	switch category {
	case "productUpdates":
		return p.ProductUpdates
	case "tutorials":
		return p.Tutorials
	case "offers":
		return p.Offers
	}
	return false
}
