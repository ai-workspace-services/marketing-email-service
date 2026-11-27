package marketing

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/ai-workspace-services/marketing-email-service/internal/auth"
)

type testEnv struct {
	db       *gorm.DB
	store    *Store
	dir      *MemoryAccountDirectory
	svc      *Service
	verifier *auth.Verifier
	router   *gin.Engine
	priv     ed25519.PrivateKey
	root     AccountUser
	admin    AccountUser
	user     AccountUser
	sent     []EmailMessage
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open("file:"+uuid.NewString()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore(db)
	if err := store.AutoMigrate(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
	})

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	dir := NewMemoryAccountDirectory()
	now := time.Now().UTC().Add(-48 * time.Hour)
	root := AccountUser{ID: uuid.NewString(), Name: "root", Email: "root@example.com", Role: auth.RoleRoot, Active: true, EmailVerified: true, CreatedAt: now}
	admin := AccountUser{ID: uuid.NewString(), Name: "admin", Email: "admin@example.com", Role: auth.RoleAdmin, Active: true, EmailVerified: true, CreatedAt: now}
	user := AccountUser{ID: uuid.NewString(), Name: "user", Email: "user@example.com", Role: auth.RoleUser, Active: true, EmailVerified: true, CreatedAt: now}
	dir.PutUser(root)
	dir.PutUser(admin)
	dir.PutUser(user)

	env := &testEnv{
		db:    db,
		store: store,
		dir:   dir,
		priv:  priv,
		root:  root,
		admin: admin,
		user:  user,
	}

	sender := SenderFunc(func(_ context.Context, msg EmailMessage) error {
		env.sent = append(env.sent, msg)
		return nil
	})
	env.svc = NewService(store, dir, ServiceConfig{
		Sender:           sender,
		SenderConfigured: true,
		PollInterval:     60 * time.Second,
		WorkerEnabled:    true,
		Version:          "test",
	})
	env.verifier = auth.NewVerifier(auth.VerifierConfig{
		StaticEd25519: map[string]ed25519.PublicKey{"test-k1": pub},
		InternalToken: "internal-token",
	})
	env.router = NewRouter(Server{
		Service:  env.svc,
		Verifier: env.verifier,
	})

	_, err = store.SaveEmailManagementSettings(context.Background(), EmailManagementSettings{
		CompanyName:   "Example LLC",
		PostalAddress: "Example street",
		ContactEmail:  "support@example.com",
		ConsoleURL:    "https://console.example",
	}, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func (e *testEnv) tokenFor(t *testing.T, u AccountUser) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, auth.Claims{
		UserID: u.ID,
		Email:  u.Email,
		Roles:  []string{u.Role},
		MFA:    true,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   u.ID,
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})
	tok.Header["kid"] = "test-k1"
	signed, err := tok.SignedString(e.priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func (e *testEnv) request(t *testing.T, method, path string, actor *AccountUser, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if actor != nil {
		req.Header.Set("Authorization", "Bearer "+e.tokenFor(t, *actor))
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func (e *testEnv) consent(t *testing.T, u AccountUser) {
	t.Helper()
	if _, err := e.store.SaveEmailPreferences(context.Background(), u.ID, EmailPreferences{
		ProductUpdates: true,
		Tutorials:      true,
		Frequency:      "important",
	}, "account_settings"); err != nil {
		t.Fatal(err)
	}
}

func (e *testEnv) queueOne(t *testing.T) EmailDelivery {
	t.Helper()
	ctx := context.Background()
	c, err := e.store.CreateEmailCampaign(ctx, EmailCampaign{
		Kind:         "feature",
		Subject:      "New feature",
		Body:         "Use the new feature",
		Audience:     "all",
		DeliveryMode: "important",
	}, e.root.ID)
	if err != nil {
		t.Fatal(err)
	}
	row := NewEmailDelivery(e.user, c.ID, "", c.Subject, c.Body, "", "", "productUpdates", "important", "all", time.Now().UTC())
	if err = e.store.QueueEmailCampaign(ctx, c, []EmailDelivery{row}); err != nil {
		t.Fatal(err)
	}
	return row
}

func TestHealthAndReadinessEndpoints(t *testing.T) {
	e := newTestEnv(t)
	for _, path := range []string{"/healthz", "/readyz", "/api/health", "/api/ping"} {
		rec := e.request(t, http.MethodGet, path, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200 (body=%s)", path, rec.Code, rec.Body.String())
		}
	}
}

func TestOnboardingStepInitQueriesFirstAndNeverBlindlyRewrites(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	// Seed only "hello" with custom subject/activatedAt; ListOnboardingSteps should keep "hello" intact and insert only missing defaults.
	customActivated := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := e.db.Create(&EmailOnboardingStep{
		ID:          "hello",
		Version:     4,
		Enabled:     false,
		Subject:     "Custom Hello",
		Body:        "Custom Body",
		DelayHours:  0,
		ActivatedAt: customActivated,
		UpdatedBy:   e.root.ID,
		UpdatedAt:   customActivated,
	}).Error; err != nil {
		t.Fatal(err)
	}

	steps, err := e.store.ListOnboardingSteps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 3 {
		t.Fatalf("expected 3 steps, got %d", len(steps))
	}
	if steps[0].ID != "hello" || steps[0].Version != 4 || steps[0].Subject != "Custom Hello" {
		t.Fatalf("existing step was overwritten: %+v", steps[0])
	}

	// Subsequent calls must not mutate UpdatedAt or Version.
	beforeSecond := steps[1].UpdatedAt
	steps2, err := e.store.ListOnboardingSteps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !steps2[1].UpdatedAt.Equal(beforeSecond) || steps2[1].Version != 1 {
		t.Fatalf("repeated ListOnboardingSteps mutated row: before=%v after=%v", beforeSecond, steps2[1].UpdatedAt)
	}
}

func TestEmailManagementAndSelfService(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	settingsPath := "/api/auth/admin/email-management"

	for _, actor := range []*AccountUser{nil, &e.user, &e.admin} {
		rec := e.request(t, http.MethodGet, settingsPath, actor, nil)
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Fatalf("non-root accessed settings: %d", rec.Code)
		}
	}

	// Read current version (1) and update to version 2.
	rec := e.request(t, http.MethodGet, settingsPath, &e.root, nil)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var current EmailManagementSettings
	_ = json.Unmarshal(rec.Body.Bytes(), &current)
	current.CompanyName = "Example <LLC>"
	rec = e.request(t, http.MethodPut, settingsPath, &e.root, current)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	// Stale version update rejected with 409.
	rec = e.request(t, http.MethodPut, settingsPath, &e.root, current)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale settings accepted: %d", rec.Code)
	}

	rec = e.request(t, http.MethodPost, settingsPath+"/preview", &e.root, map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var preview map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &preview)
	if !strings.Contains(preview["htmlBody"], "&lt;LLC&gt;") {
		t.Fatalf("expected HTML-escaped company name in preview: %s", preview["htmlBody"])
	}

	prefToken, err := e.store.IssueEmailPreferenceToken(ctx, e.user.ID, e.user.Email, "preferences")
	if err != nil {
		t.Fatal(err)
	}
	unsubToken, err := e.store.IssueEmailPreferenceToken(ctx, e.user.ID, e.user.Email, "unsubscribe")
	if err != nil {
		t.Fatal(err)
	}

	prefPath := "/api/auth/email-preferences?key=" + prefToken
	rec = e.request(t, http.MethodGet, prefPath, nil, nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected preference GET: %d headers=%v", rec.Code, rec.Header())
	}
	var p EmailPreferences
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if p.ProductUpdates || p.Tutorials || p.Offers {
		t.Fatal("default opted into marketing")
	}
	p.ProductUpdates = true
	p.Offers = true
	rec = e.request(t, http.MethodPut, prefPath, nil, p)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &p)

	// Token purpose isolation: unsubscribe token cannot read or mutate preferences.
	rec = e.request(t, http.MethodPut, "/api/auth/email-preferences?key="+unsubToken, nil, p)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("token purpose bypass: %d", rec.Code)
	}
	// GET /email-unsubscribe must not mutate state (returns 404).
	rec = e.request(t, http.MethodGet, "/api/auth/email-unsubscribe?key="+unsubToken, nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET unsubscribe unexpected status: %d", rec.Code)
	}
	for range 2 {
		rec = e.request(t, http.MethodPost, "/api/auth/email-unsubscribe?key="+unsubToken, nil, nil)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("POST unsubscribe failed: %d", rec.Code)
		}
	}
	// Stale preference save after unsubscribe must fail with 409.
	rec = e.request(t, http.MethodPut, prefPath, nil, p)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale preference save after unsubscribe: %d", rec.Code)
	}

	// Authenticated JWT preference read without ?key= also works.
	rec = e.request(t, http.MethodGet, "/api/auth/email-preferences", &e.user, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"offers":false`) {
		t.Fatalf("JWT preference read failed: %d %s", rec.Code, rec.Body.String())
	}

	var eventCount int64
	e.db.Model(&EmailPreferenceEvent{}).Where("user_id = ?", e.user.ID).Count(&eventCount)
	if eventCount != 3 {
		t.Fatalf("expected 3 consent audit events, got %d", eventCount)
	}

	// Expired token is rejected.
	e.db.Model(&EmailPreferenceToken{}).Where("purpose = ? AND user_id = ?", "preferences", e.user.ID).Update("expires_at", time.Now().UTC().Add(-time.Hour))
	rec = e.request(t, http.MethodGet, prefPath, nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired token accepted: %d", rec.Code)
	}

	// Mailbox change invalidates old unsubscribe token.
	updatedUser := e.user
	updatedUser.Email = "changed@example.com"
	e.dir.PutUser(updatedUser)
	rec = e.request(t, http.MethodPost, "/api/auth/email-unsubscribe?key="+unsubToken, nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("old mailbox token accepted: %d", rec.Code)
	}
}

func TestCampaignPreviewLaunchUnsubscribeAndDispatch(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	for _, actor := range []*AccountUser{&e.user, &e.admin} {
		rec := e.request(t, http.MethodGet, "/api/auth/admin/email-campaigns", actor, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("non-root campaign access: %d", rec.Code)
		}
	}

	rec := e.request(t, http.MethodPost, "/api/auth/admin/email-campaigns", &e.root, map[string]any{
		"kind":         "app_release",
		"subject":      "App 2.0",
		"body":         "App update details",
		"audience":     "all",
		"deliveryMode": "important",
	})
	if rec.Code != http.StatusCreated {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var campaign EmailCampaign
	_ = json.Unmarshal(rec.Body.Bytes(), &campaign)

	rec = e.request(t, http.MethodPost, "/api/auth/admin/email-campaigns/"+campaign.ID+"/preview", &e.root, nil)
	var p struct {
		Version        uint64 `json:"version"`
		Recipients     int    `json:"recipients"`
		AudienceDigest string `json:"audienceDigest"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if p.Recipients != 0 {
		t.Fatal("unconsented audience should be 0")
	}

	e.consent(t, e.user)
	rec = e.request(t, http.MethodPost, "/api/auth/admin/email-campaigns/"+campaign.ID+"/preview", &e.root, nil)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if p.Recipients != 1 {
		t.Fatalf("expected 1 consented recipient, got %d (%s)", p.Recipients, rec.Body.String())
	}

	launchPath := "/api/auth/admin/email-campaigns/" + campaign.ID + "/launch"
	rec = e.request(t, http.MethodPost, launchPath, &e.root, p)
	if rec.Code != http.StatusAccepted {
		t.Fatal(rec.Code, rec.Body.String())
	}
	rec = e.request(t, http.MethodPost, launchPath, &e.root, p)
	if rec.Code != http.StatusConflict {
		t.Fatal("duplicate campaign queued")
	}

	if err := e.store.UnsubscribeEmail(ctx, e.user.ID, "unsubscribe_link"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.DispatchBatch(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if len(e.sent) != 0 {
		t.Fatal("queued mail ignored unsubscribe")
	}
	stats, _ := e.store.EmailDeliveryStats(ctx, campaign.ID)
	if stats["suppressed"] != 1 {
		t.Fatalf("expected suppressed=1, got %+v", stats)
	}
}

func TestCampaignSendRetryUncertainAndLease(t *testing.T) {
	e := newTestEnv(t)
	e.consent(t, e.user)
	ctx := context.Background()

	row := e.queueOne(t)
	attempt := 0
	e.svc.SetSender(SenderFunc(func(_ context.Context, msg EmailMessage) error {
		attempt++
		if attempt == 1 {
			return &textproto.Error{Code: 451, Msg: "temporary rejection"}
		}
		e.sent = append(e.sent, msg)
		return nil
	}), true)

	if _, err := e.svc.DispatchBatch(ctx, 10); err != nil {
		t.Fatal(err)
	}
	var loaded EmailDelivery
	e.db.First(&loaded, "id = ?", row.ID)
	if loaded.Status != "retry" || loaded.Attempts != 1 {
		t.Fatalf("temporary rejection not queued for retry: %+v", loaded)
	}

	e.db.Model(&EmailDelivery{}).Where("id = ?", row.ID).Update("due_at", time.Now().UTC().Add(-time.Minute))
	if _, err := e.svc.DispatchBatch(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if len(e.sent) != 1 || !strings.HasPrefix(e.sent[0].Subject, "AD:") || e.sent[0].UnsubscribeURL == "" {
		t.Fatalf("expected 1 delivered marketing email with AD prefix and unsubscribe URL, got %+v", e.sent)
	}

	// Unknown SMTP outcome marks uncertain and requires acknowledgeUnknown=true.
	row2 := e.queueOne(t)
	e.db.Model(&EmailDelivery{}).Where("id = ?", row.ID).Update("sent_at", time.Now().UTC().Add(-10*24*time.Hour))
	e.svc.SetSender(SenderFunc(func(context.Context, EmailMessage) error {
		return errors.New("connection closed after DATA")
	}), true)
	if _, err := e.svc.DispatchBatch(ctx, 10); err != nil {
		t.Fatal(err)
	}
	var loaded2 EmailDelivery
	e.db.First(&loaded2, "id = ?", row2.ID)
	if loaded2.Status != "uncertain" {
		t.Fatalf("expected uncertain status, got %s", loaded2.Status)
	}
	if err := e.store.RetryEmailDelivery(ctx, row2.ID, false); !errors.Is(err, ErrEmailQueueConflict) {
		t.Fatalf("expected ErrEmailQueueConflict without ackUnknown, got %v", err)
	}
	if err := e.store.RetryEmailDelivery(ctx, row2.ID, true); err != nil {
		t.Fatal(err)
	}
	e.svc.SetSender(SenderFunc(func(_ context.Context, msg EmailMessage) error {
		e.sent = append(e.sent, msg)
		return nil
	}), true)
	if _, err := e.svc.DispatchBatch(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if len(e.sent) != 2 {
		t.Fatalf("expected 2 sent after verified retry, got %d", len(e.sent))
	}

	// Lease serialization: ClaimEmailDelivery serializes per-user sends and marks expired sending leases as uncertain.
	row3 := e.queueOne(t)
	row4 := e.queueOne(t)
	now := time.Now().UTC()
	claimed, err := e.store.ClaimEmailDelivery(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.ClaimEmailDelivery(ctx, now); !errors.Is(err, ErrNoEmailDelivery) {
		t.Fatalf("expected ErrNoEmailDelivery while recipient lease held, got %v", err)
	}
	if err := e.store.MarkEmailSending(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	past := now.Add(-time.Minute)
	e.db.Model(&EmailDelivery{}).Where("id = ?", claimed.ID).Update("lease_until", past)
	e.db.Model(&EmailRecipientLease{}).Where("user_id = ?", claimed.UserID).Update("expires_at", past)
	// Next claim marks expired sending delivery as uncertain and claims row4.
	claimedNext, err := e.store.ClaimEmailDelivery(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if claimedNext.ID == claimed.ID || (claimed.ID == row3.ID && claimedNext.ID != row4.ID) {
		t.Fatalf("expected next delivery to be claimed, got %s", claimedNext.ID)
	}
	var expiredSending EmailDelivery
	e.db.First(&expiredSending, "id = ?", claimed.ID)
	if expiredSending.Status != "uncertain" {
		t.Fatalf("expected expired sending delivery to become uncertain, got %s", expiredSending.Status)
	}

	// Root confirm-accepted resolves uncertain without resending.
	recConfirm := e.request(t, http.MethodPost, "/api/auth/admin/email-deliveries/"+claimed.ID+"/confirm-accepted", &e.root, map[string]any{"confirmed": true})
	if recConfirm.Code != http.StatusNoContent {
		t.Fatalf("confirm-accepted failed: %d %s", recConfirm.Code, recConfirm.Body.String())
	}
	var confirmed EmailDelivery
	e.db.First(&confirmed, "id = ?", claimed.ID)
	if confirmed.Status != "sent" || confirmed.SentAt == nil {
		t.Fatalf("expected confirmed delivery to be sent, got %+v", confirmed)
	}
}

func TestAudienceClassificationAndOnboardingSequence(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()

	freeUser := AccountUser{ID: uuid.NewString(), Name: "free", Email: "free@example.com", Role: auth.RoleUser, Active: true, EmailVerified: true, CreatedAt: now}
	subUntil := now.Add(5 * 24 * time.Hour)
	subUser := AccountUser{ID: uuid.NewString(), Name: "sub", Email: "sub@example.com", Role: auth.RoleUser, Active: true, EmailVerified: true, CreatedAt: now, SubscriptionValidUntil: &subUntil}
	teamUser := AccountUser{ID: uuid.NewString(), Name: "team", Email: "team@example.com", Role: auth.RoleUser, Active: true, EmailVerified: true, CreatedAt: now}
	e.dir.PutUser(freeUser)
	e.dir.PutUser(subUser)
	e.dir.PutUser(teamUser)
	e.dir.PutTeam(NetworkTeam{ID: "team-1", Name: "Team One", Active: true, ValidFrom: now.Add(-time.Hour), ValidUntil: now.Add(24 * time.Hour)})
	e.dir.PutMembership(NetworkMembership{UserID: teamUser.ID, TeamID: "team-1"})

	if ok, _ := e.svc.EmailAudienceMatches(ctx, &freeUser, "free", now); !ok {
		t.Fatal("expected freeUser to match free")
	}
	if ok, _ := e.svc.EmailAudienceMatches(ctx, &subUser, "subscriber", now); !ok {
		t.Fatal("expected subUser to match subscriber")
	}
	if ok, _ := e.svc.EmailAudienceMatches(ctx, &teamUser, "team", now); !ok {
		t.Fatal("expected teamUser to match team")
	}
	if ok, _ := e.svc.EmailAudienceMatches(ctx, &teamUser, "free", now); ok {
		t.Fatal("teamUser must not match free")
	}

	// Onboarding enrollment for newly created verified user.
	for _, id := range []string{"hello", "first_steps", "discover_more"} {
		delay := 24
		if id == "hello" {
			delay = 0
		}
		if err := e.store.SaveOnboardingStep(ctx, EmailOnboardingStep{
			ID:         id,
			Enabled:    true,
			Subject:    "Hello {{name}}",
			Body:       "Setup guide",
			DelayHours: delay,
		}, e.root.ID); err != nil {
			t.Fatal(err)
		}
	}

	newUser := AccountUser{
		ID:            uuid.NewString(),
		Name:          "newbie",
		Email:         "newbie@example.com",
		Role:          auth.RoleUser,
		Active:        true,
		EmailVerified: true,
		CreatedAt:     time.Now().UTC().Add(time.Second),
	}
	e.dir.PutUser(newUser)

	// Internal enroll endpoint requires INTERNAL_SERVICE_TOKEN.
	reqBad := httptest.NewRequest(http.MethodPost, "/api/internal/marketing-email/onboarding/enroll", strings.NewReader(`{"userId":"`+newUser.ID+`"}`))
	reqBad.Header.Set("Content-Type", "application/json")
	recBad := httptest.NewRecorder()
	e.router.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without internal token, got %d", recBad.Code)
	}

	reqOK := httptest.NewRequest(http.MethodPost, "/api/internal/marketing-email/onboarding/enroll", strings.NewReader(`{"userId":"`+newUser.ID+`"}`))
	reqOK.Header.Set("Content-Type", "application/json")
	reqOK.Header.Set("X-Internal-Service-Token", "internal-token")
	recOK := httptest.NewRecorder()
	e.router.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusAccepted {
		t.Fatalf("expected 202 from internal enroll, got %d (%s)", recOK.Code, recOK.Body.String())
	}

	var count int64
	e.db.Model(&EmailDelivery{}).Where("user_id = ?", newUser.ID).Count(&count)
	if count != 3 {
		t.Fatalf("expected 3 onboarding deliveries, got %d", count)
	}

	// Make "hello" due now and dispatch; only "hello" sends without AD: prefix or unsubscribe header.
	e.db.Model(&EmailDelivery{}).Where("user_id = ? AND step_id = ?", newUser.ID, "hello").Update("due_at", time.Now().UTC().Add(-time.Minute))
	if _, err := e.svc.DispatchBatch(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if len(e.sent) != 1 || e.sent[0].UnsubscribeURL != "" || strings.HasPrefix(e.sent[0].Subject, "AD:") {
		t.Fatalf("welcome step missing or misclassified as promo: %+v", e.sent)
	}

	// Old user created before onboarding activation is not backfilled.
	if err := e.svc.EnrollEmailOnboarding(ctx, &e.user); err != nil {
		t.Fatal(err)
	}
	e.db.Model(&EmailDelivery{}).Where("user_id = ?", e.user.ID).Count(&count)
	if count != 0 {
		t.Fatalf("old user backfilled into onboarding: %d", count)
	}
}
