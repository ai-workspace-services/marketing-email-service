package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"gorm.io/gorm"
)

const (
	RoleRoot     = "root"
	RoleAdmin    = "admin"
	RoleOperator = "operator"
	RoleUser     = "user"
	RoleReadOnly = "readonly"
	RoleDemo     = "demo"
)

// Claims matches the access token claims minted by ai-workspace-services/accounts.
type Claims struct {
	UserID string   `json:"user_id"`
	Email  string   `json:"email"`
	Roles  []string `json:"roles"`
	MFA    bool     `json:"mfa_verified"`
	jwt.RegisteredClaims
}

// UserInfo holds the authenticated identity and optional shared-DB account state.
type UserInfo struct {
	ID          string
	Email       string
	Role        string
	Roles       []string
	Groups      []string
	Permissions []string
	Active      bool
	Suspended   bool
	ReadOnly    bool
}

// UserReader optionally resolves live user active/suspension/role metadata from shared DB.
type UserReader interface {
	LookupUserByID(ctx context.Context, userID string) (*UserInfo, error)
}

// GORMUserReader reads user identity and suspension state from the shared accounts database.
// It supports both the production accounts PostgreSQL schema (`uuid`, `username`, `active`, etc.)
// and a normalized `users` table with `id` column if used in lightweight local setups.
type GORMUserReader struct {
	db *gorm.DB
}

// NewGORMUserReader constructs a UserReader backed by GORM.
func NewGORMUserReader(db *gorm.DB) *GORMUserReader {
	if db == nil {
		return nil
	}
	return &GORMUserReader{db: db}
}

func (r *GORMUserReader) LookupUserByID(ctx context.Context, userID string) (*UserInfo, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("user lookup store unavailable")
	}
	id := strings.TrimSpace(userID)
	if id == "" {
		return nil, errors.New("user not found")
	}

	idCol := "uuid"
	if r.db.Migrator().HasColumn("users", "id") && !r.db.Migrator().HasColumn("users", "uuid") {
		idCol = "id"
	}

	activeExpr := "true"
	if r.db.Migrator().HasColumn("users", "active") {
		activeExpr = "coalesce(active, true)"
	}
	roleExpr := "'user'"
	if r.db.Migrator().HasColumn("users", "role") {
		roleExpr = "coalesce(role, 'user')"
	}
	groupsExpr := "'[]'"
	if r.db.Migrator().HasColumn("users", "groups") {
		groupsExpr = "coalesce(groups::text, '[]')"
		if r.db.Dialector.Name() == "sqlite" {
			groupsExpr = "coalesce(groups, '[]')"
		}
	}
	permsExpr := "'[]'"
	if r.db.Migrator().HasColumn("users", "permissions") {
		permsExpr = "coalesce(permissions::text, '[]')"
		if r.db.Dialector.Name() == "sqlite" {
			permsExpr = "coalesce(permissions, '[]')"
		}
	}

	query := fmt.Sprintf(
		"SELECT %s::text, coalesce(email, ''), %s, %s, %s, %s FROM users WHERE %s = ? LIMIT 1",
		idCol, roleExpr, activeExpr, groupsExpr, permsExpr, idCol,
	)
	if r.db.Dialector.Name() == "sqlite" {
		query = fmt.Sprintf(
			"SELECT %s, coalesce(email, ''), %s, %s, %s, %s FROM users WHERE %s = ? LIMIT 1",
			idCol, roleExpr, activeExpr, groupsExpr, permsExpr, idCol,
		)
	}

	var (
		rowID     string
		email     string
		role      string
		active    bool
		groupsRaw sql.NullString
		permsRaw  sql.NullString
	)
	sqlDB, err := r.db.DB()
	if err != nil {
		return nil, err
	}
	if r.db.Dialector.Name() == "postgres" {
		query = strings.Replace(query, "WHERE "+idCol+" = ?", "WHERE "+idCol+"::text = $1", 1)
	}
	if err := sqlDB.QueryRowContext(ctx, query, id).Scan(&rowID, &email, &role, &active, &groupsRaw, &permsRaw); err != nil {
		return nil, err
	}

	role = strings.TrimSpace(role)
	if role == "" {
		role = RoleUser
	}
	info := &UserInfo{
		ID:     strings.TrimSpace(rowID),
		Email:  strings.ToLower(strings.TrimSpace(email)),
		Role:   role,
		Roles:  []string{role},
		Active: active,
	}
	if strings.TrimSpace(groupsRaw.String) != "" {
		_ = json.Unmarshal([]byte(groupsRaw.String), &info.Groups)
	}
	if strings.TrimSpace(permsRaw.String) != "" {
		_ = json.Unmarshal([]byte(permsRaw.String), &info.Permissions)
	}
	info.ReadOnly = isReadOnlyRoleOrGroup(info.Role, info.Groups)

	if r.db.Migrator().HasTable("account_quota_states") {
		var suspendState sql.NullString
		keyCol := "user_id"
		if r.db.Migrator().HasColumn("account_quota_states", "account_uuid") {
			keyCol = "account_uuid"
		}
		q := "SELECT suspend_state FROM account_quota_states WHERE " + keyCol + " = ?"
		if r.db.Dialector.Name() == "postgres" {
			q = "SELECT suspend_state FROM account_quota_states WHERE " + keyCol + "::text = $1"
		}
		if err := sqlDB.QueryRowContext(ctx, q, info.ID).Scan(&suspendState); err == nil {
			info.Suspended = strings.EqualFold(strings.TrimSpace(suspendState.String), "suspended")
		}
	}
	return info, nil
}

func isReadOnlyRoleOrGroup(role string, groups []string) bool {
	if strings.EqualFold(strings.TrimSpace(role), RoleReadOnly) || strings.EqualFold(strings.TrimSpace(role), RoleDemo) {
		return true
	}
	for _, g := range groups {
		if strings.EqualFold(strings.TrimSpace(g), "ReadOnly Role") {
			return true
		}
	}
	return false
}

// JWK represents an Ed25519 JSON Web Key.
type JWK struct {
	KeyType   string `json:"kty"`
	Curve     string `json:"crv"`
	Algorithm string `json:"alg"`
	Use       string `json:"use"`
	KeyID     string `json:"kid"`
	X         string `json:"x"`
}

// JWKS represents a JSON Web Key Set returned by accounts.
type JWKS struct {
	Keys []JWK `json:"keys"`
}

// VerifierConfig configures offline JWKS + HS256 fallback + internal service auth.
type VerifierConfig struct {
	JWKSURL       string
	AccessSecret  string
	InternalToken string
	CacheTTL      time.Duration
	RefreshMinGap time.Duration
	HTTPClient    *http.Client
	StaticEd25519 map[string]ed25519.PublicKey
	UserReader    UserReader
}

// Verifier validates user JWTs offline and internal service tokens in constant time.
type Verifier struct {
	jwksURL       string
	accessSecret  string
	internalToken string
	cacheTTL      time.Duration
	refreshMinGap time.Duration
	httpClient    *http.Client
	userReader    UserReader

	mu          sync.RWMutex
	keys        map[string]ed25519.PublicKey
	lastFetched time.Time
}

// VerifierConfigFromEnv builds a VerifierConfig from standard environment variables.
func VerifierConfigFromEnv(userReader UserReader) VerifierConfig {
	return VerifierConfig{
		JWKSURL:       strings.TrimSpace(os.Getenv("ACCOUNTS_JWKS_URL")),
		AccessSecret:  strings.TrimSpace(os.Getenv("JWT_ACCESS_SECRET")),
		InternalToken: strings.TrimSpace(os.Getenv("INTERNAL_SERVICE_TOKEN")),
		CacheTTL:      5 * time.Minute,
		RefreshMinGap: 5 * time.Second,
		HTTPClient:    &http.Client{Timeout: 5 * time.Second},
		UserReader:    userReader,
	}
}

// NewVerifier creates a JWT and internal-token Verifier.
func NewVerifier(cfg VerifierConfig) *Verifier {
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = 5 * time.Minute
	}
	if cfg.RefreshMinGap <= 0 {
		cfg.RefreshMinGap = 5 * time.Second
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}
	keys := make(map[string]ed25519.PublicKey, len(cfg.StaticEd25519))
	for k, v := range cfg.StaticEd25519 {
		keys[k] = append(ed25519.PublicKey(nil), v...)
	}
	return &Verifier{
		jwksURL:       cfg.JWKSURL,
		accessSecret:  cfg.AccessSecret,
		internalToken: cfg.InternalToken,
		cacheTTL:      cfg.CacheTTL,
		refreshMinGap: cfg.RefreshMinGap,
		httpClient:    cfg.HTTPClient,
		userReader:    cfg.UserReader,
		keys:          keys,
	}
}

// SetPublicKey registers or updates a static Ed25519 verification key.
func (v *Verifier) SetPublicKey(kid string, pub ed25519.PublicKey) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.keys == nil {
		v.keys = make(map[string]ed25519.PublicKey)
	}
	v.keys[kid] = append(ed25519.PublicKey(nil), pub...)
}

func (v *Verifier) ed25519Key(ctx context.Context, kid string) (ed25519.PublicKey, error) {
	now := time.Now()
	v.mu.RLock()
	pub, ok := v.pickKeyLocked(kid)
	expired := v.jwksURL != "" && (v.lastFetched.IsZero() || now.Sub(v.lastFetched) > v.cacheTTL)
	canRefresh := v.jwksURL != "" && (v.lastFetched.IsZero() || now.Sub(v.lastFetched) >= v.refreshMinGap)
	v.mu.RUnlock()

	if ok && !expired {
		return pub, nil
	}
	if canRefresh {
		if err := v.refreshJWKS(ctx); err == nil {
			v.mu.RLock()
			pub, ok = v.pickKeyLocked(kid)
			v.mu.RUnlock()
			if ok {
				return pub, nil
			}
		} else if ok {
			return pub, nil
		}
	} else if ok {
		return pub, nil
	}
	return nil, fmt.Errorf("signing key %q not found", kid)
}

func (v *Verifier) pickKeyLocked(kid string) (ed25519.PublicKey, bool) {
	if kid != "" {
		pub, ok := v.keys[kid]
		return pub, ok
	}
	if len(v.keys) == 1 {
		for _, pub := range v.keys {
			return pub, true
		}
	}
	return nil, false
}

func (v *Verifier) refreshJWKS(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.jwksURL, nil)
	if err != nil {
		return err
	}
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("jwks endpoint returned status %d", resp.StatusCode)
	}
	var doc JWKS
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return err
	}
	parsed := make(map[string]ed25519.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.KeyType != "OKP" || k.Curve != "Ed25519" || strings.TrimSpace(k.KeyID) == "" {
			continue
		}
		raw, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil {
			raw, err = base64.URLEncoding.DecodeString(k.X)
		}
		if err != nil || len(raw) != ed25519.PublicKeySize {
			continue
		}
		parsed[k.KeyID] = ed25519.PublicKey(raw)
	}
	v.mu.Lock()
	for kid, pub := range parsed {
		v.keys[kid] = pub
	}
	v.lastFetched = time.Now()
	v.mu.Unlock()
	return nil
}

// ValidateAccessToken validates an Ed25519 (JWKS) or HS256 (transition fallback) JWT.
func (v *Verifier) ValidateAccessToken(ctx context.Context, rawToken string) (*Claims, error) {
	token, err := jwt.ParseWithClaims(rawToken, &Claims{}, func(token *jwt.Token) (any, error) {
		switch token.Method.(type) {
		case *jwt.SigningMethodEd25519:
			kid, _ := token.Header["kid"].(string)
			return v.ed25519Key(ctx, strings.TrimSpace(kid))
		case *jwt.SigningMethodHMAC:
			if v.accessSecret == "" {
				return nil, errors.New("HS256 verification key not configured")
			}
			return []byte(v.accessSecret), nil
		default:
			return nil, fmt.Errorf("unsupported JWT algorithm: %v", token.Header["alg"])
		}
	})
	if err != nil {
		return nil, err
	}
	claims, ok := token.Claims.(*Claims)
	if !ok || !token.Valid {
		return nil, errors.New("invalid access token")
	}
	return claims, nil
}

type contextKey string

const (
	userIDKey   contextKey = "user_id"
	emailKey    contextKey = "email"
	rolesKey    contextKey = "roles"
	userInfoKey contextKey = "user_info"
)

// GetUserID returns the authenticated user's ID from the Gin request context.
func GetUserID(c *gin.Context) string {
	val, _ := c.Request.Context().Value(userIDKey).(string)
	return val
}

// GetUserInfo returns the authenticated UserInfo from the Gin request context.
func GetUserInfo(c *gin.Context) *UserInfo {
	val, _ := c.Request.Context().Value(userInfoKey).(*UserInfo)
	return val
}

func extractBearerOrCookie(c *gin.Context) string {
	if authHeader := c.GetHeader("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
		if token := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer ")); token != "" {
			return token
		}
	}
	if cookie, err := c.Cookie("xc_session"); err == nil && strings.TrimSpace(cookie) != "" {
		return strings.TrimSpace(cookie)
	}
	return ""
}

// AuthenticateRequest verifies the request JWT and returns the resolved UserInfo.
func (v *Verifier) AuthenticateRequest(c *gin.Context) (*UserInfo, int, string, string) {
	token := extractBearerOrCookie(c)
	if token == "" {
		return nil, http.StatusUnauthorized, "unauthorized", "missing authorization header"
	}
	claims, err := v.ValidateAccessToken(c.Request.Context(), token)
	if err != nil || strings.TrimSpace(claims.UserID) == "" || claims.UserID == "system" {
		return nil, http.StatusUnauthorized, "invalid_token", "invalid or expired token"
	}
	info := &UserInfo{
		ID:     strings.TrimSpace(claims.UserID),
		Email:  strings.ToLower(strings.TrimSpace(claims.Email)),
		Roles:  claims.Roles,
		Active: true,
	}
	if len(claims.Roles) > 0 {
		info.Role = strings.TrimSpace(claims.Roles[0])
	} else {
		info.Role = RoleUser
	}
	info.ReadOnly = isReadOnlyRoleOrGroup(info.Role, info.Groups)
	if v.userReader != nil {
		dbInfo, dbErr := v.userReader.LookupUserByID(c.Request.Context(), info.ID)
		if dbErr != nil || dbInfo == nil {
			return nil, http.StatusUnauthorized, "user_not_found", "user not found"
		}
		if !dbInfo.Active || dbInfo.Suspended {
			return nil, http.StatusForbidden, "account_suspended", "your account has been suspended"
		}
		info = dbInfo
	}
	return info, http.StatusOK, "", ""
}

// WithUserInfo stores info on the Gin request context.
func WithUserInfo(c *gin.Context, info *UserInfo) {
	if info == nil {
		return
	}
	ctx := context.WithValue(c.Request.Context(), userIDKey, info.ID)
	ctx = context.WithValue(ctx, emailKey, info.Email)
	ctx = context.WithValue(ctx, rolesKey, info.Roles)
	ctx = context.WithValue(ctx, userInfoKey, info)
	c.Request = c.Request.WithContext(ctx)
}

// AuthMiddleware verifies JWTs offline (via JWKS or HS256 fallback) and optionally validates active status via UserReader.
func (v *Verifier) AuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		info, status, code, msg := v.AuthenticateRequest(c)
		if info == nil {
			c.JSON(status, gin.H{"error": code, "message": msg})
			c.Abort()
			return
		}
		WithUserInfo(c, info)
		c.Next()
	}
}

// IsRootRole reports whether role is root-equivalent.
func IsRootRole(role string) bool {
	r := strings.ToLower(strings.TrimSpace(role))
	return r == RoleRoot || r == "superadmin"
}

// IsAdminOrRootRole reports whether role is admin or root-equivalent.
func IsAdminOrRootRole(role string) bool {
	r := strings.ToLower(strings.TrimSpace(role))
	return IsRootRole(r) || r == RoleAdmin
}

// RequireEmailRoot enforces that the authenticated caller is an active, non-readonly root account.
func (v *Verifier) RequireEmailRoot(c *gin.Context) (*UserInfo, bool) {
	info := GetUserInfo(c)
	if info == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized", "message": "authentication is required"})
		return nil, false
	}
	if !info.Active || info.Suspended {
		c.JSON(http.StatusForbidden, gin.H{"error": "account_suspended", "message": "your account has been suspended"})
		return nil, false
	}
	if !IsRootRole(info.Role) || info.ReadOnly {
		c.JSON(http.StatusForbidden, gin.H{"error": "root_only", "message": "root only"})
		return nil, false
	}
	return info, true
}

// InternalAuthMiddleware protects internal control-plane endpoints using INTERNAL_SERVICE_TOKEN.
func (v *Verifier) InternalAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if v.internalToken == "" {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "internal_auth_not_configured"})
			c.Abort()
			return
		}
		candidate := strings.TrimSpace(c.GetHeader("X-Internal-Service-Token"))
		if candidate == "" {
			if authHeader := c.GetHeader("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
				candidate = strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
			}
		}
		if len(candidate) == 0 || subtle.ConstantTimeCompare([]byte(candidate), []byte(v.internalToken)) != 1 {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid_internal_token"})
			c.Abort()
			return
		}
		c.Next()
	}
}
