package marketing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

const MaxUserListPageSize = 500

// ErrAccountNotFound is returned when an account lookup finds no matching user.
var ErrAccountNotFound = errors.New("account user not found")

// EmailCampaign represents an admin-authored marketing announcement campaign.
type EmailCampaign struct {
	ID           string    `gorm:"primaryKey;type:text" json:"id"`
	Version      uint64    `gorm:"not null" json:"version"`
	Kind         string    `gorm:"not null;type:text" json:"kind"`
	Subject      string    `gorm:"not null;type:text" json:"subject"`
	Body         string    `gorm:"not null;type:text" json:"body"`
	ActionLabel  string    `gorm:"not null;type:text" json:"actionLabel"`
	ActionURL    string    `gorm:"not null;type:text" json:"actionUrl"`
	Audience     string    `gorm:"not null;type:text" json:"audience"`
	DeliveryMode string    `gorm:"not null;type:text" json:"deliveryMode"`
	Status       string    `gorm:"not null;type:text;index" json:"status"`
	CreatedBy    string    `gorm:"not null;type:text" json:"createdBy"`
	CreatedAt    time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt    time.Time `gorm:"not null" json:"updatedAt"`
}

// EmailOnboardingStep defines a step in the post-registration onboarding email sequence.
type EmailOnboardingStep struct {
	ID                  string    `gorm:"primaryKey;type:text" json:"id"`
	Version             uint64    `gorm:"not null" json:"version"`
	Enabled             bool      `gorm:"not null" json:"enabled"`
	Subject             string    `gorm:"not null;type:text" json:"subject"`
	Body                string    `gorm:"not null;type:text" json:"body"`
	ActionLabel         string    `gorm:"not null;type:text" json:"actionLabel"`
	ActionURL           string    `gorm:"not null;type:text" json:"actionUrl"`
	SubjectEn           string    `gorm:"not null;type:text;default:''" json:"subjectEn"`
	BodyEn              string    `gorm:"not null;type:text;default:''" json:"bodyEn"`
	ActionLabelEn       string    `gorm:"not null;type:text;default:''" json:"actionLabelEn"`
	DelayHours          int       `gorm:"not null" json:"delayHours"`
	MaxAgeHours         int       `gorm:"not null;default:0" json:"maxAgeHours"`
	SkipPaidSubscribers bool      `gorm:"not null;default:false" json:"skipPaidSubscribers"`
	ActivatedAt         time.Time `gorm:"not null" json:"activatedAt"`
	UpdatedBy           string    `gorm:"not null;type:text" json:"updatedBy"`
	UpdatedAt           time.Time `gorm:"not null" json:"updatedAt"`
}

// EmailDelivery represents a durable queued/dispatched email delivery record.
type EmailDelivery struct {
	ID           string     `gorm:"primaryKey;type:text" json:"id"`
	DedupeKey    string     `gorm:"not null;type:text;uniqueIndex" json:"-"`
	CampaignID   string     `gorm:"not null;type:text;index;uniqueIndex:idx_email_delivery_identity,priority:1" json:"campaignId"`
	StepID       string     `gorm:"not null;type:text;uniqueIndex:idx_email_delivery_identity,priority:2" json:"stepId"`
	UserID       string     `gorm:"not null;type:text;index;uniqueIndex:idx_email_delivery_identity,priority:3" json:"userId"`
	Email        string     `gorm:"not null;type:text" json:"-"`
	Subject      string     `gorm:"not null;type:text" json:"subject"`
	Body         string     `gorm:"not null;type:text" json:"-"`
	ActionLabel  string     `gorm:"not null;type:text" json:"-"`
	ActionURL    string     `gorm:"not null;type:text" json:"-"`
	Category     string     `gorm:"not null;type:text" json:"category"`
	DeliveryMode string     `gorm:"not null;type:text" json:"deliveryMode"`
	Audience     string     `gorm:"not null;type:text" json:"-"`
	Status       string     `gorm:"not null;type:text;index" json:"status"`
	Attempts     int        `gorm:"not null" json:"attempts"`
	DueAt        time.Time  `gorm:"not null;index" json:"dueAt"`
	LeaseToken   string     `gorm:"not null;type:text" json:"-"`
	LeaseUntil   *time.Time `json:"-"`
	SentAt       *time.Time `gorm:"index" json:"sentAt"`
	LastError    string     `gorm:"not null;type:text" json:"lastError"`
	CreatedAt    time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt    time.Time  `gorm:"not null" json:"updatedAt"`
}

// EmailRecipientLease serializes outbound marketing/onboarding sends per user.
type EmailRecipientLease struct {
	UserID    string    `gorm:"primaryKey;type:text"`
	Token     string    `gorm:"not null;type:text"`
	ExpiresAt time.Time `gorm:"not null"`
}

// EmailSuppression records bounce/complaint address suppressions.
type EmailSuppression struct {
	Email     string    `gorm:"primaryKey;type:text" json:"email"`
	Reason    string    `gorm:"not null;type:text" json:"reason"`
	UpdatedBy string    `gorm:"not null;type:text" json:"updatedBy"`
	CreatedAt time.Time `gorm:"not null" json:"createdAt"`
}

// EmailManagementSetting stores sender identity and console URL for compliance footers.
type EmailManagementSetting struct {
	ID                   string `gorm:"primaryKey;type:text"`
	Version              uint64 `gorm:"not null"`
	CompanyName          string `gorm:"not null;type:text"`
	PostalAddress        string `gorm:"not null;type:text"`
	ContactEmail         string `gorm:"not null;type:text"`
	ConsoleURL           string `gorm:"not null;type:text"`
	SlackInviteURL       string `gorm:"not null;type:text;default:''"`
	SlackInviteExpiresAt *time.Time
	UpdatedBy            string    `gorm:"not null;type:text"`
	UpdatedAt            time.Time `gorm:"not null"`
}

// EmailPreference stores a user's explicit marketing consent and cadence choice.
type EmailPreference struct {
	UserID         string    `gorm:"primaryKey;type:text"`
	ProductUpdates bool      `gorm:"not null"`
	Tutorials      bool      `gorm:"not null"`
	Offers         bool      `gorm:"not null"`
	Frequency      string    `gorm:"not null;type:text"`
	Version        uint64    `gorm:"not null"`
	UpdatedAt      time.Time `gorm:"not null"`
}

// EmailPreferenceToken stores scoped opaque capability tokens for preference/unsubscribe links.
type EmailPreferenceToken struct {
	Hash      string    `gorm:"primaryKey;type:text"`
	UserID    string    `gorm:"not null;type:text;index"`
	Email     string    `gorm:"not null;type:text"`
	Purpose   string    `gorm:"not null;type:text"`
	ExpiresAt time.Time `gorm:"not null;index"`
}

// EmailPreferenceEvent records immutable consent audit events.
type EmailPreferenceEvent struct {
	ID            string    `gorm:"primaryKey;type:text"`
	UserID        string    `gorm:"not null;type:text;index"`
	Source        string    `gorm:"not null;type:text"`
	PolicyVersion string    `gorm:"not null;type:text"`
	Preferences   string    `gorm:"not null;type:text"`
	CreatedAt     time.Time `gorm:"not null"`
}

// EmailManagementSettings is the JSON payload for sender identity configuration.
type EmailManagementSettings struct {
	Version              uint64     `json:"version"`
	CompanyName          string     `json:"companyName"`
	PostalAddress        string     `json:"postalAddress"`
	ContactEmail         string     `json:"contactEmail"`
	ConsoleURL           string     `json:"consoleUrl"`
	SlackInviteURL       string     `json:"slackInviteUrl"`
	SlackInviteExpiresAt *time.Time `json:"slackInviteExpiresAt"`
}

// EmailPreferences is the JSON payload for user email preferences.
type EmailPreferences struct {
	ProductUpdates bool   `json:"productUpdates"`
	Tutorials      bool   `json:"tutorials"`
	Offers         bool   `json:"offers"`
	Frequency      string `json:"frequency"`
	Version        uint64 `json:"version"`
}

// AccountUser is the read-only projection of an account user from accounts DB.
type AccountUser struct {
	ID                     string
	Name                   string
	Email                  string
	Role                   string
	Groups                 []string
	Active                 bool
	EmailVerified          bool
	ReadOnly               bool
	CreatedAt              time.Time
	SubscriptionValidFrom  *time.Time
	SubscriptionValidUntil *time.Time
}

// NetworkTeam represents an active dedicated network team in accounts DB.
type NetworkTeam struct {
	ID         string
	Name       string
	ValidFrom  time.Time
	ValidUntil time.Time
	Active     bool
}

// NetworkMembership represents a user's team membership in accounts DB.
type NetworkMembership struct {
	UserID string
	TeamID string
}

// Subscription represents a billing subscription record in accounts DB.
type Subscription struct {
	ID     string
	UserID string
	Kind   string
	Status string
	Meta   map[string]any
}

// AccountDirectory provides read-only lookups against accounts user/team/subscription/blacklist data.
type AccountDirectory interface {
	GetUserByID(ctx context.Context, userID string) (*AccountUser, error)
	ListUsersPage(ctx context.Context, afterID string, limit int) ([]AccountUser, error)
	IsBlacklisted(ctx context.Context, email string) (bool, error)
	GetNetworkMembership(ctx context.Context, userID string) (NetworkMembership, error)
	ListNetworkTeams(ctx context.Context) ([]NetworkTeam, error)
	ListSubscriptionsByUser(ctx context.Context, userID string) ([]Subscription, error)
	ReferralExtensionEnd(ctx context.Context, subscriptionID string) (time.Time, error)
}

// GORMAccountDirectory reads shared PostgreSQL tables owned by ai-workspace-services/accounts.
type GORMAccountDirectory struct {
	db *gorm.DB
}

// NewGORMAccountDirectory creates a read-only directory backed by shared accounts DB.
func NewGORMAccountDirectory(db *gorm.DB) *GORMAccountDirectory {
	if db == nil {
		return nil
	}
	return &GORMAccountDirectory{db: db}
}

func (d *GORMAccountDirectory) isPostgres() bool {
	return d != nil && d.db != nil && d.db.Dialector.Name() == "postgres"
}

func (d *GORMAccountDirectory) placeholder(n int) string {
	if d.isPostgres() {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

func (d *GORMAccountDirectory) userIDColumn() string {
	if d.db.Migrator().HasColumn("users", "id") && !d.db.Migrator().HasColumn("users", "uuid") {
		return "id"
	}
	return "uuid"
}

func (d *GORMAccountDirectory) selectUserSQL(whereClause string) string {
	idCol := d.userIDColumn()
	idExpr := idCol
	if d.isPostgres() {
		idExpr = idCol + "::text"
	}
	nameExpr := "coalesce(username, '')"
	if d.db.Migrator().HasColumn("users", "name") && !d.db.Migrator().HasColumn("users", "username") {
		nameExpr = "coalesce(name, '')"
	}
	verifiedExpr := "false"
	if d.db.Migrator().HasColumn("users", "email_verified_at") {
		verifiedExpr = "(email_verified_at IS NOT NULL)"
	} else if d.db.Migrator().HasColumn("users", "email_verified") {
		verifiedExpr = "coalesce(email_verified, false)"
	}
	roleExpr := "'user'"
	if d.db.Migrator().HasColumn("users", "role") {
		roleExpr = "coalesce(role, 'user')"
	}
	groupsExpr := "'[]'"
	if d.db.Migrator().HasColumn("users", "groups") {
		groupsExpr = "coalesce(groups, '[]')"
		if d.isPostgres() {
			groupsExpr = "coalesce(groups::text, '[]')"
		}
	}
	activeExpr := "true"
	if d.db.Migrator().HasColumn("users", "active") {
		activeExpr = "coalesce(active, true)"
	}
	createdExpr := "created_at"
	if !d.db.Migrator().HasColumn("users", "created_at") {
		createdExpr = "CURRENT_TIMESTAMP"
	}
	subFromExpr := "NULL"
	if d.db.Migrator().HasColumn("users", "subscription_valid_from") {
		subFromExpr = "subscription_valid_from"
	}
	subUntilExpr := "NULL"
	if d.db.Migrator().HasColumn("users", "subscription_valid_until") {
		subUntilExpr = "subscription_valid_until"
	}
	return fmt.Sprintf(
		"SELECT %s, %s, coalesce(email, ''), %s, %s, %s, %s, %s, %s, %s FROM users %s",
		idExpr, nameExpr, verifiedExpr, roleExpr, groupsExpr, activeExpr, createdExpr, subFromExpr, subUntilExpr, whereClause,
	)
}

func scanAccountUser(scanner interface{ Scan(...any) error }) (*AccountUser, error) {
	var (
		id            string
		name          string
		email         string
		emailVerified bool
		role          string
		groupsRaw     sql.NullString
		active        bool
		createdAt     sql.NullTime
		validFrom     sql.NullTime
		validUntil    sql.NullTime
	)
	if err := scanner.Scan(&id, &name, &email, &emailVerified, &role, &groupsRaw, &active, &createdAt, &validFrom, &validUntil); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrAccountNotFound
		}
		return nil, err
	}
	u := &AccountUser{
		ID:            strings.TrimSpace(id),
		Name:          strings.TrimSpace(name),
		Email:         strings.ToLower(strings.TrimSpace(email)),
		Role:          strings.TrimSpace(role),
		Active:        active,
		EmailVerified: emailVerified,
	}
	if strings.TrimSpace(groupsRaw.String) != "" {
		_ = json.Unmarshal([]byte(groupsRaw.String), &u.Groups)
	}
	u.ReadOnly = isReadOnlyAccount(u.Role, u.Groups)
	if createdAt.Valid {
		u.CreatedAt = createdAt.Time.UTC()
	}
	if validFrom.Valid {
		t := validFrom.Time.UTC()
		u.SubscriptionValidFrom = &t
	}
	if validUntil.Valid {
		t := validUntil.Time.UTC()
		u.SubscriptionValidUntil = &t
	}
	return u, nil
}

func isReadOnlyAccount(role string, groups []string) bool {
	if strings.EqualFold(strings.TrimSpace(role), "readonly") || strings.EqualFold(strings.TrimSpace(role), "demo") {
		return true
	}
	for _, g := range groups {
		if strings.EqualFold(strings.TrimSpace(g), "ReadOnly Role") {
			return true
		}
	}
	return false
}

func (d *GORMAccountDirectory) GetUserByID(ctx context.Context, userID string) (*AccountUser, error) {
	if d == nil || d.db == nil {
		return nil, ErrAccountNotFound
	}
	sqlDB, err := d.db.DB()
	if err != nil {
		return nil, err
	}
	idCol := d.userIDColumn()
	where := fmt.Sprintf("WHERE %s = %s LIMIT 1", idCol, d.placeholder(1))
	if d.isPostgres() {
		where = fmt.Sprintf("WHERE %s::text = %s LIMIT 1", idCol, d.placeholder(1))
	}
	row := sqlDB.QueryRowContext(ctx, d.selectUserSQL(where), strings.TrimSpace(userID))
	return scanAccountUser(row)
}

func (d *GORMAccountDirectory) ListUsersPage(ctx context.Context, afterID string, limit int) ([]AccountUser, error) {
	if d == nil || d.db == nil {
		return nil, nil
	}
	if limit <= 0 || limit > MaxUserListPageSize {
		return nil, errors.New("user page limit is out of range")
	}
	sqlDB, err := d.db.DB()
	if err != nil {
		return nil, err
	}
	idCol := d.userIDColumn()
	var (
		query string
		args  []any
	)
	if strings.TrimSpace(afterID) == "" {
		query = d.selectUserSQL(fmt.Sprintf("ORDER BY %s ASC LIMIT %s", idCol, d.placeholder(1)))
		args = []any{limit}
	} else {
		cmpCol := idCol
		if d.isPostgres() {
			cmpCol = idCol + "::text"
		}
		query = d.selectUserSQL(fmt.Sprintf("WHERE %s > %s ORDER BY %s ASC LIMIT %s", cmpCol, d.placeholder(1), idCol, d.placeholder(2)))
		args = []any{strings.TrimSpace(afterID), limit}
	}
	rows, err := sqlDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	users := make([]AccountUser, 0, limit)
	for rows.Next() {
		u, err := scanAccountUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, *u)
	}
	return users, rows.Err()
}

func (d *GORMAccountDirectory) IsBlacklisted(ctx context.Context, email string) (bool, error) {
	if d == nil || d.db == nil || !d.db.Migrator().HasTable("email_blacklist") {
		return false, nil
	}
	sqlDB, err := d.db.DB()
	if err != nil {
		return false, err
	}
	var exists bool
	q := fmt.Sprintf("SELECT EXISTS(SELECT 1 FROM email_blacklist WHERE lower(email) = %s)", d.placeholder(1))
	err = sqlDB.QueryRowContext(ctx, q, strings.ToLower(strings.TrimSpace(email))).Scan(&exists)
	return exists, err
}

func (d *GORMAccountDirectory) GetNetworkMembership(ctx context.Context, userID string) (NetworkMembership, error) {
	member := NetworkMembership{UserID: userID}
	if d == nil || d.db == nil || !d.db.Migrator().HasTable("network_team_members") {
		return member, nil
	}
	sqlDB, err := d.db.DB()
	if err != nil {
		return member, err
	}
	col := "user_uuid"
	if d.isPostgres() {
		col = "user_uuid::text"
	}
	q := fmt.Sprintf("SELECT coalesce(team_id, '') FROM network_team_members WHERE %s = %s LIMIT 1", col, d.placeholder(1))
	err = sqlDB.QueryRowContext(ctx, q, strings.TrimSpace(userID)).Scan(&member.TeamID)
	if errors.Is(err, sql.ErrNoRows) {
		return member, nil
	}
	return member, err
}

func (d *GORMAccountDirectory) ListNetworkTeams(ctx context.Context) ([]NetworkTeam, error) {
	if d == nil || d.db == nil || !d.db.Migrator().HasTable("network_teams") {
		return nil, nil
	}
	sqlDB, err := d.db.DB()
	if err != nil {
		return nil, err
	}
	rows, err := sqlDB.QueryContext(ctx, "SELECT id, name, valid_from, valid_until, active FROM network_teams ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var teams []NetworkTeam
	for rows.Next() {
		var t NetworkTeam
		if err := rows.Scan(&t.ID, &t.Name, &t.ValidFrom, &t.ValidUntil, &t.Active); err != nil {
			return nil, err
		}
		teams = append(teams, t)
	}
	return teams, rows.Err()
}

func (d *GORMAccountDirectory) ListSubscriptionsByUser(ctx context.Context, userID string) ([]Subscription, error) {
	if d == nil || d.db == nil || !d.db.Migrator().HasTable("subscriptions") {
		return nil, nil
	}
	sqlDB, err := d.db.DB()
	if err != nil {
		return nil, err
	}
	idExpr := "uuid::text"
	userCol := "user_uuid::text"
	if !d.isPostgres() {
		idExpr = "uuid"
		userCol = "user_uuid"
	}
	q := fmt.Sprintf("SELECT %s, kind, status, meta FROM subscriptions WHERE %s = %s ORDER BY created_at DESC", idExpr, userCol, d.placeholder(1))
	rows, err := sqlDB.QueryContext(ctx, q, strings.TrimSpace(userID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Subscription
	for rows.Next() {
		var (
			id, kind, status string
			metaRaw          []byte
		)
		if err := rows.Scan(&id, &kind, &status, &metaRaw); err != nil {
			return nil, err
		}
		sub := Subscription{ID: id, UserID: userID, Kind: kind, Status: status}
		if len(metaRaw) > 0 {
			_ = json.Unmarshal(metaRaw, &sub.Meta)
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

func (d *GORMAccountDirectory) ReferralExtensionEnd(ctx context.Context, subscriptionID string) (time.Time, error) {
	if d == nil || d.db == nil || !d.isPostgres() || !d.db.Migrator().HasTable("finance_invoices") || !d.db.Migrator().HasTable("subscription_extension_ledger") {
		return time.Time{}, nil
	}
	sqlDB, err := d.db.DB()
	if err != nil {
		return time.Time{}, err
	}
	var end sql.NullTime
	err = sqlDB.QueryRowContext(ctx, `SELECT (p.base_end + COALESCE(e.days,0) * interval '1 day')
FROM public.subscriptions s
CROSS JOIN LATERAL (
  SELECT MAX(fi.service_period_end) AS base_end
  FROM public.finance_invoices fi JOIN public.finance_payments fp ON fp.invoice_id=fi.id
  WHERE fi.subscription_uuid=s.uuid AND fi.provider='stripe' AND fp.provider='stripe'
    AND (fi.description IN ('Verified XConnect subscription invoice','Verified XConnect inviter subscription invoice') OR EXISTS(SELECT 1 FROM public.referral_verified_invoices proof WHERE proof.invoice_id=fi.id))
    AND fi.service_period_start IS NOT NULL AND fi.service_period_end > fi.service_period_start
    AND NOT EXISTS(SELECT 1 FROM public.finance_refunds fr WHERE fr.payment_id=fp.id)
    AND NOT EXISTS(SELECT 1 FROM public.referral_payment_risks rk WHERE rk.provider_invoice_id=fi.provider_invoice_id)
) p
CROSS JOIN LATERAL (
  SELECT COALESCE(SUM(days),0) AS days FROM public.subscription_extension_ledger
  WHERE subscription_uuid=s.uuid AND status='applied'
) e
WHERE s.uuid::text=$1`, strings.TrimSpace(subscriptionID)).Scan(&end)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}
	if end.Valid {
		return end.Time.UTC(), nil
	}
	return time.Time{}, nil
}

// MemoryAccountDirectory is an in-memory AccountDirectory implementation for tests.
type MemoryAccountDirectory struct {
	mu            sync.RWMutex
	users         map[string]AccountUser
	blacklist     map[string]bool
	teams         map[string]NetworkTeam
	memberships   map[string]NetworkMembership
	subscriptions map[string][]Subscription
	extensions    map[string]time.Time
}

// NewMemoryAccountDirectory constructs an empty MemoryAccountDirectory for unit tests.
func NewMemoryAccountDirectory() *MemoryAccountDirectory {
	return &MemoryAccountDirectory{
		users:         make(map[string]AccountUser),
		blacklist:     make(map[string]bool),
		teams:         make(map[string]NetworkTeam),
		memberships:   make(map[string]NetworkMembership),
		subscriptions: make(map[string][]Subscription),
		extensions:    make(map[string]time.Time),
	}
}

func (m *MemoryAccountDirectory) PutUser(u AccountUser) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u.Email = strings.ToLower(strings.TrimSpace(u.Email))
	if u.Role == "" {
		u.Role = "user"
	}
	u.ReadOnly = isReadOnlyAccount(u.Role, u.Groups)
	m.users[u.ID] = u
}

func (m *MemoryAccountDirectory) SetBlacklisted(email string, blocked bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	email = strings.ToLower(strings.TrimSpace(email))
	if blocked {
		m.blacklist[email] = true
	} else {
		delete(m.blacklist, email)
	}
}

func (m *MemoryAccountDirectory) PutTeam(t NetworkTeam) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.teams[t.ID] = t
}

func (m *MemoryAccountDirectory) PutMembership(mem NetworkMembership) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.memberships[mem.UserID] = mem
}

func (m *MemoryAccountDirectory) PutSubscription(sub Subscription) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.subscriptions[sub.UserID] = append(m.subscriptions[sub.UserID], sub)
}

func (m *MemoryAccountDirectory) GetUserByID(_ context.Context, userID string) (*AccountUser, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.users[strings.TrimSpace(userID)]
	if !ok {
		return nil, ErrAccountNotFound
	}
	copyU := u
	return &copyU, nil
}

func (m *MemoryAccountDirectory) ListUsersPage(_ context.Context, afterID string, limit int) ([]AccountUser, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > MaxUserListPageSize {
		return nil, errors.New("user page limit is out of range")
	}
	ids := make([]string, 0, len(m.users))
	for id := range m.users {
		if afterID == "" || id > afterID {
			ids = append(ids, id)
		}
	}
	// Deterministic lexicographical ordering matching PostgreSQL ORDER BY uuid ASC.
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && ids[j] < ids[j-1]; j-- {
			ids[j], ids[j-1] = ids[j-1], ids[j]
		}
	}
	if len(ids) > limit {
		ids = ids[:limit]
	}
	out := make([]AccountUser, 0, len(ids))
	for _, id := range ids {
		out = append(out, m.users[id])
	}
	return out, nil
}

func (m *MemoryAccountDirectory) IsBlacklisted(_ context.Context, email string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.blacklist[strings.ToLower(strings.TrimSpace(email))], nil
}

func (m *MemoryAccountDirectory) GetNetworkMembership(_ context.Context, userID string) (NetworkMembership, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if mem, ok := m.memberships[userID]; ok {
		return mem, nil
	}
	return NetworkMembership{UserID: userID}, nil
}

func (m *MemoryAccountDirectory) ListNetworkTeams(_ context.Context) ([]NetworkTeam, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]NetworkTeam, 0, len(m.teams))
	for _, t := range m.teams {
		out = append(out, t)
	}
	return out, nil
}

func (m *MemoryAccountDirectory) ListSubscriptionsByUser(_ context.Context, userID string) ([]Subscription, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	subs := m.subscriptions[userID]
	out := make([]Subscription, len(subs))
	copy(out, subs)
	return out, nil
}

func (m *MemoryAccountDirectory) ReferralExtensionEnd(_ context.Context, subscriptionID string) (time.Time, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.extensions[subscriptionID], nil
}
