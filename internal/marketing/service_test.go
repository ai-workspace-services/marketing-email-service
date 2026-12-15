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
			ID:                  id,
			Enabled:             true,
			Subject:             "Hello {{name}}",
			Body:                "Setup guide",
			DelayHours:          delay,
			SkipPaidSubscribers: id == "discover_more",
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

func TestOnboardingWindowAndBatchBackfillIdempotent(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// Configure steps: hello (0-24h), first_steps (24-72h), discover_more (72-168h, skipPaid=true)
	steps, err := e.store.ListOnboardingSteps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		s.Enabled = true
		if s.ID == "discover_more" {
			s.SkipPaidSubscribers = true
		}
		if err := e.store.SaveOnboardingStep(ctx, s, e.root.ID); err != nil {
			t.Fatal(err)
		}
	}

	created30hAgo := now.Add(-30 * time.Hour)
	createAgedUser := func(name, email string) AccountUser {
		u := AccountUser{
			ID:            uuid.NewString(),
			Name:          name,
			Email:         email,
			Role:          auth.RoleUser,
			Active:        true,
			EmailVerified: true,
			CreatedAt:     created30hAgo,
		}
		e.dir.PutUser(u)
		if _, err := e.store.SaveEmailPreferences(ctx, u.ID, EmailPreferences{
			Tutorials: true,
			Offers:    true,
			Frequency: "important",
		}, "account_settings"); err != nil {
			t.Fatal(err)
		}
		return u
	}

	freeUser := createAgedUser("Free User", "free-30h@example.com")
	paidUser := createAgedUser("Paid User", "paid-30h@example.com")
	teamUser := createAgedUser("Team User", "team-30h@example.com")

	e.dir.PutSubscription(Subscription{
		ID:     uuid.NewString(),
		UserID: paidUser.ID,
		Kind:   "subscription",
		Status: "active",
		Meta:   map[string]any{"expiresAt": now.Add(24 * time.Hour).Format(time.RFC3339)},
	})
	e.dir.PutTeam(NetworkTeam{
		ID:         "team-30h",
		Name:       "Team 30h",
		Active:     true,
		ValidFrom:  now.Add(-time.Hour),
		ValidUntil: now.Add(24 * time.Hour),
	})
	e.dir.PutMembership(NetworkMembership{
		UserID: teamUser.ID,
		TeamID: "team-30h",
	})

	// Auto-enrollment for freeUser (30h old) must NOT enroll hello (MaxAgeHours=24).
	e.db.Model(&EmailOnboardingStep{}).Where("id = ?", "hello").Update("activated_at", created30hAgo.Add(-time.Hour))
	e.db.Model(&EmailOnboardingStep{}).Where("id = ?", "first_steps").Update("activated_at", created30hAgo.Add(time.Hour))
	if err := e.svc.EnrollEmailOnboarding(ctx, &freeUser); err != nil {
		t.Fatal(err)
	}
	var helloCount int64
	e.db.Model(&EmailDelivery{}).Where("user_id = ? AND step_id = ?", freeUser.ID, "hello").Count(&helloCount)
	if helloCount != 0 {
		t.Fatalf("expected 30h-old user not to auto-enroll in hello (0-24h), got %d", helloCount)
	}

	// Preview batch for first_steps: must be read-only.
	rec := e.request(t, http.MethodPost, "/api/auth/admin/email-onboarding-batch/preview", &e.root, map[string]any{
		"stepIds": []string{"first_steps"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var prevResp struct {
		TotalEligible int `json:"totalEligible"`
		Steps         []struct {
			StepID               string `json:"stepId"`
			Enabled              bool   `json:"enabled"`
			WindowConfigured     bool   `json:"windowConfigured"`
			WindowMatched        int    `json:"windowMatched"`
			SkippedPaid          int    `json:"skippedPaid"`
			SkippedAlreadyQueued int    `json:"skippedAlreadyQueued"`
			SkippedIneligible    int    `json:"skippedIneligible"`
			Eligible             int    `json:"eligible"`
			Recipients           []struct {
				UserID    string `json:"userId"`
				Name      string `json:"name"`
				Email     string `json:"email"`
				CreatedAt string `json:"createdAt"`
			} `json:"recipients"`
			RenderedPreview *struct {
				Subject     string `json:"subject"`
				Body        string `json:"body"`
				ActionLabel string `json:"actionLabel"`
				ActionURL   string `json:"actionUrl"`
			} `json:"renderedPreview"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &prevResp); err != nil {
		t.Fatal(err)
	}
	if prevResp.TotalEligible != 1 || len(prevResp.Steps) != 1 {
		t.Fatalf("unexpected preview response: %+v", prevResp)
	}
	st0 := prevResp.Steps[0]
	if !st0.Enabled || !st0.WindowConfigured || st0.WindowMatched != 4 || st0.SkippedPaid != 2 || st0.SkippedIneligible != 1 || st0.Eligible != 1 {
		t.Fatalf("unexpected step preview stats: %+v", st0)
	}
	if len(st0.Recipients) != 1 || st0.Recipients[0].UserID != freeUser.ID || st0.Recipients[0].Email != freeUser.Email || st0.Recipients[0].Name != "Free User" || st0.Recipients[0].CreatedAt == "" {
		t.Fatalf("unexpected preview recipients: %+v", st0.Recipients)
	}
	if st0.RenderedPreview == nil || st0.RenderedPreview.Subject == "" || st0.RenderedPreview.Body == "" {
		t.Fatalf("expected renderedPreview on enabled step preview: %+v", st0.RenderedPreview)
	}
	if strings.Contains(st0.RenderedPreview.Subject, "{{name}}") || strings.Contains(st0.RenderedPreview.Body, "{{name}}") || strings.Contains(st0.RenderedPreview.Body, "{{slack_url}}") {
		t.Fatalf("expected variables substituted in renderedPreview: %+v", st0.RenderedPreview)
	}
	var deliveryCount int64
	e.db.Model(&EmailDelivery{}).Count(&deliveryCount)
	if deliveryCount != 0 || len(e.sent) != 0 {
		t.Fatalf("preview mutated DB or sent email: deliveries=%d sent=%d", deliveryCount, len(e.sent))
	}

	// Send without confirm=true -> 400
	rec = e.request(t, http.MethodPost, "/api/auth/admin/email-onboarding-batch/send", &e.root, map[string]any{
		"stepIds": []string{"first_steps"},
		"confirm": false,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when confirm=false, got %d", rec.Code)
	}

	// Send when sender is not configured -> 503
	e.svc.SetSender(NoopSender, false)
	rec = e.request(t, http.MethodPost, "/api/auth/admin/email-onboarding-batch/send", &e.root, map[string]any{
		"stepIds": []string{"first_steps"},
		"confirm": true,
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when sender unconfigured, got %d", rec.Code)
	}
	e.svc.SetSender(SenderFunc(func(_ context.Context, msg EmailMessage) error {
		e.sent = append(e.sent, msg)
		return nil
	}), true)

	// Send with confirm=true -> enrolls freeUser only (1) and dispatches it (1).
	rec = e.request(t, http.MethodPost, "/api/auth/admin/email-onboarding-batch/send", &e.root, map[string]any{
		"stepIds": []string{"first_steps"},
		"confirm": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("send status=%d body=%s", rec.Code, rec.Body.String())
	}
	var sendResp struct {
		Enrolled   int `json:"enrolled"`
		Dispatched int `json:"dispatched"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sendResp); err != nil {
		t.Fatal(err)
	}
	if sendResp.Enrolled != 1 || sendResp.Dispatched != 1 || len(e.sent) != 1 || e.sent[0].To[0] != freeUser.Email {
		t.Fatalf("unexpected send response: %+v sent=%d", sendResp, len(e.sent))
	}

	// Second send is idempotent: enrolls 0, sends nothing new.
	rec = e.request(t, http.MethodPost, "/api/auth/admin/email-onboarding-batch/send", &e.root, map[string]any{
		"stepIds": []string{"first_steps"},
		"confirm": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("second send status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sendResp); err != nil {
		t.Fatal(err)
	}
	if sendResp.Enrolled != 0 || len(e.sent) != 1 {
		t.Fatalf("second send was not idempotent: %+v sent=%d", sendResp, len(e.sent))
	}

	// Step with MaxAgeHours == 0 reports windowConfigured=false and skips users.
	loadedSteps, _ := e.store.ListOnboardingSteps(ctx)
	for _, s := range loadedSteps {
		if s.ID == "hello" {
			s.MaxAgeHours = 0
			if err := e.store.SaveOnboardingStep(ctx, s, e.root.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	rec = e.request(t, http.MethodPost, "/api/auth/admin/email-onboarding-batch/preview", &e.root, map[string]any{"stepIds": []string{"hello"}})
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &prevResp)
	if prevResp.Steps[0].WindowConfigured || prevResp.TotalEligible != 0 {
		t.Fatalf("expected windowConfigured=false when maxAgeHours=0, got %+v", prevResp.Steps[0])
	}
}

func TestOnboardingSendTimePaidSkipAndWindowExpiry(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()

	steps, err := e.store.ListOnboardingSteps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		s.Enabled = true
		if s.ID == "first_steps" || s.ID == "discover_more" {
			s.SkipPaidSubscribers = true
		}
		if err := e.store.SaveOnboardingStep(ctx, s, e.root.ID); err != nil {
			t.Fatal(err)
		}
	}

	uPaidLater := AccountUser{
		ID: uuid.NewString(), Name: "Paid Later", Email: "paid-later@example.com",
		Role: auth.RoleUser, Active: true, EmailVerified: true,
		CreatedAt: now.Add(-30 * time.Hour),
	}
	e.dir.PutUser(uPaidLater)
	if _, err := e.store.SaveEmailPreferences(ctx, uPaidLater.ID, EmailPreferences{Tutorials: true, Frequency: "important"}, "account_settings"); err != nil {
		t.Fatal(err)
	}
	e.db.Model(&EmailOnboardingStep{}).Where("id = ?", "first_steps").Update("activated_at", uPaidLater.CreatedAt.Add(-time.Hour))
	if err := e.svc.EnrollEmailOnboarding(ctx, &uPaidLater); err != nil {
		t.Fatal(err)
	}
	e.dir.PutSubscription(Subscription{
		ID: uuid.NewString(), UserID: uPaidLater.ID, Kind: "subscription", Status: "active",
		Meta: map[string]any{"expiresAt": now.Add(24 * time.Hour).Format(time.RFC3339)},
	})

	uExpired := AccountUser{
		ID: uuid.NewString(), Name: "Expired", Email: "expired@example.com",
		Role: auth.RoleUser, Active: true, EmailVerified: true,
		CreatedAt: now.Add(-200 * time.Hour),
	}
	e.dir.PutUser(uExpired)
	if _, err := e.store.SaveEmailPreferences(ctx, uExpired.ID, EmailPreferences{Offers: true, Frequency: "important"}, "account_settings"); err != nil {
		t.Fatal(err)
	}
	dExpired := NewEmailDelivery(uExpired, "", "discover_more", "Discover", "Body", "", "", "offers", "important", "free", now.Add(-time.Minute))
	dExpired.CreatedAt = time.Now().UTC().Add(time.Second)
	if err := e.store.InsertEmailDeliveries(ctx, []EmailDelivery{dExpired}); err != nil {
		t.Fatal(err)
	}

	if _, err := e.svc.DispatchBatch(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if len(e.sent) != 0 {
		t.Fatalf("expected 0 sent emails, got %d", len(e.sent))
	}

	var gotPaid, gotExpired EmailDelivery
	e.db.First(&gotPaid, "user_id = ? AND step_id = ?", uPaidLater.ID, "first_steps")
	if gotPaid.Status != "suppressed" || gotPaid.LastError != "paid_subscriber_skipped" {
		t.Fatalf("expected suppressed/paid_subscriber_skipped, got status=%s err=%s", gotPaid.Status, gotPaid.LastError)
	}
	e.db.First(&gotExpired, "id = ?", dExpired.ID)
	if gotExpired.Status != "cancelled" || gotExpired.LastError != "window_expired" {
		t.Fatalf("expected cancelled/window_expired, got status=%s err=%s", gotExpired.Status, gotExpired.LastError)
	}
}

func TestOnboardingBilingualMergeAndVariables(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()

	shortStep := EmailOnboardingStep{
		ID:            "hello",
		Enabled:       true,
		Subject:       "你好 {{name}}",
		Body:          "中文正文\n加入 Slack：{{slack_url}}\n请查看详情",
		ActionLabel:   "打开控制台",
		ActionURL:     "https://console.example/panel",
		SubjectEn:     "Hello {{name}}",
		BodyEn:        "English body\nJoin Slack: {{slack_url}}\nSee details",
		ActionLabelEn: "Open Console",
		DelayHours:    0,
		MaxAgeHours:   24,
	}
	subj, body, label := mergeBilingual(shortStep)
	if subj != "你好 {{name}} | Hello {{name}}" {
		t.Fatalf("unexpected merged subject: %q", subj)
	}
	wantBody := "中文正文\n加入 Slack：{{slack_url}}\n请查看详情\n\n----------------------------------------\nEnglish\n\nEnglish body\nJoin Slack: {{slack_url}}\nSee details"
	if body != wantBody {
		t.Fatalf("unexpected merged body:\ngot:  %q\nwant: %q", body, wantBody)
	}
	if label != "打开控制台 / Open Console" {
		t.Fatalf("unexpected merged actionLabel: %q", label)
	}

	longSubjStep := shortStep
	longSubjStep.Subject = strings.Repeat("中", 40) // 120 bytes
	longSubjStep.SubjectEn = strings.Repeat("a", 90)
	longSubj, _, _ := mergeBilingual(longSubjStep)
	if longSubj != longSubjStep.Subject {
		t.Fatalf("expected fallback to primary subject when > 200 bytes, got %q", longSubj)
	}

	steps, _ := e.store.ListOnboardingSteps(ctx)
	for _, s := range steps {
		if s.ID == "hello" {
			shortStep.Version = s.Version
			if err := e.store.SaveOnboardingStep(ctx, shortStep, e.root.ID); err != nil {
				t.Fatal(err)
			}
		}
	}

	expired := now.Add(-time.Hour)
	settings, err := e.store.GetEmailManagementSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	settings.SlackInviteURL = "https://join.slack.com/t/xworkmate/shared_invite/expired"
	settings.SlackInviteExpiresAt = &expired
	if settings, err = e.store.SaveEmailManagementSettings(ctx, settings, e.root.ID); err != nil {
		t.Fatal(err)
	}

	uEmptyName := AccountUser{
		ID: uuid.NewString(), Name: "   ", Email: "alice.local@example.com",
		Role: auth.RoleUser, Active: true, EmailVerified: true,
		CreatedAt: now,
	}
	e.dir.PutUser(uEmptyName)
	e.db.Model(&EmailOnboardingStep{}).Where("id = ?", "hello").Update("activated_at", now.Add(-time.Minute))
	if err := e.svc.EnrollEmailOnboarding(ctx, &uEmptyName); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.DispatchBatch(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if len(e.sent) != 1 {
		t.Fatalf("expected 1 email sent, got %d", len(e.sent))
	}
	sentExpired := e.sent[0]
	if !strings.Contains(sentExpired.Subject, "alice.local") {
		t.Fatalf("expected email local-part fallback in subject, got %q", sentExpired.Subject)
	}
	if strings.Contains(sentExpired.PlainBody, "{{slack_url}}") || strings.Contains(sentExpired.PlainBody, "加入 Slack") || strings.Contains(sentExpired.PlainBody, "Join Slack") {
		t.Fatalf("expected expired slack lines removed from plain body, got %q", sentExpired.PlainBody)
	}
	if strings.Contains(sentExpired.HTMLBody, "{{slack_url}}") || strings.Contains(sentExpired.HTMLBody, "加入 Slack") || strings.Contains(sentExpired.HTMLBody, "Join Slack") {
		t.Fatalf("expected expired slack lines removed from html body, got %q", sentExpired.HTMLBody)
	}
	if !strings.Contains(sentExpired.PlainBody, "打开控制台 / Open Console: https://console.example/panel") {
		t.Fatalf("expected bilingual action label in plain body, got %q", sentExpired.PlainBody)
	}

	// Empty Slack URL also removes {{slack_url}} lines.
	settings.SlackInviteURL = ""
	settings.SlackInviteExpiresAt = nil
	if settings, err = e.store.SaveEmailManagementSettings(ctx, settings, e.root.ID); err != nil {
		t.Fatal(err)
	}
	if got := applyEmailVariables("Hi {{name}}\nJoin: {{slack_url}}\nBye", "Bob", settings, now); got != "Hi Bob\nBye" {
		t.Fatalf("expected empty slack URL line removal, got %q", got)
	}

	// Active Slack URL substitutes {{slack_url}}.
	future := now.Add(24 * time.Hour)
	settings.SlackInviteURL = "https://join.slack.com/t/xworkmate/shared_invite/active-123"
	settings.SlackInviteExpiresAt = &future
	if _, err = e.store.SaveEmailManagementSettings(ctx, settings, e.root.ID); err != nil {
		t.Fatal(err)
	}
	u2 := AccountUser{
		ID: uuid.NewString(), Name: "Bob", Email: "bob@example.com",
		Role: auth.RoleUser, Active: true, EmailVerified: true,
		CreatedAt: now,
	}
	e.dir.PutUser(u2)
	if err := e.svc.EnrollEmailOnboarding(ctx, &u2); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.DispatchBatch(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if len(e.sent) != 2 {
		t.Fatalf("expected 2nd email sent, got %d", len(e.sent))
	}
	sentActive := e.sent[1]
	if !strings.Contains(sentActive.PlainBody, "https://join.slack.com/t/xworkmate/shared_invite/active-123") {
		t.Fatalf("expected active slack url substituted in plain body, got %q", sentActive.PlainBody)
	}
	if !strings.Contains(sentActive.HTMLBody, "https://join.slack.com/t/xworkmate/shared_invite/active-123") {
		t.Fatalf("expected active slack url substituted in html body, got %q", sentActive.HTMLBody)
	}
}

func TestOnboardingFrequencyExemptionAndIndependentDiscoverMore(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()

	steps, err := e.store.ListOnboardingSteps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		switch s.ID {
		case "hello":
			s.Enabled = true
		case "first_steps":
			s.Enabled = false
		case "discover_more":
			s.Enabled = true
			s.SkipPaidSubscribers = true
		}
		if err := e.store.SaveOnboardingStep(ctx, s, e.root.ID); err != nil {
			t.Fatal(err)
		}
	}

	u := AccountUser{
		ID: uuid.NewString(), Name: "Journey User", Email: "journey@example.com",
		Role: auth.RoleUser, Active: true, EmailVerified: true,
		CreatedAt: now.Add(-70 * time.Hour),
	}
	e.dir.PutUser(u)
	if _, err := e.store.SaveEmailPreferences(ctx, u.ID, EmailPreferences{
		ProductUpdates: true, Tutorials: true, Offers: true, Frequency: "monthly",
	}, "account_settings"); err != nil {
		t.Fatal(err)
	}

	dFirst := NewEmailDelivery(u, "", "first_steps", "First Steps", "Tutorial body", "", "", "tutorials", "important", "all", now.Add(-time.Minute))
	dDiscover := NewEmailDelivery(u, "", "discover_more", "Discover More", "Offer body", "Upgrade", "https://xconnect.svc.plus/panel/subscription", "offers", "important", "free", now.Add(-time.Minute))
	if err := e.store.InsertEmailDeliveries(ctx, []EmailDelivery{dFirst, dDiscover}); err != nil {
		t.Fatal(err)
	}
	steps, _ = e.store.ListOnboardingSteps(ctx)
	for _, s := range steps {
		if s.ID == "first_steps" {
			s.Enabled = true
			if err := e.store.SaveOnboardingStep(ctx, s, e.root.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	e.db.Model(&EmailOnboardingStep{}).Where("id IN ?", []string{"first_steps", "discover_more"}).Update("activated_at", now.Add(-time.Hour))

	if _, err := e.svc.DispatchBatch(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if len(e.sent) != 2 {
		t.Fatalf("expected both first_steps and discover_more to send in same week despite monthly frequency, got %d", len(e.sent))
	}
	for _, msg := range e.sent {
		if !strings.HasPrefix(msg.Subject, "AD:") || msg.UnsubscribeURL == "" {
			t.Fatalf("marketing onboarding message missing AD prefix or unsubscribe URL: %+v", msg)
		}
	}
	avail, err := e.store.EmailFrequencyAvailable(ctx, u.ID, "monthly", now)
	if err != nil || avail {
		t.Fatalf("expected onboarding marketing emails to count toward campaign frequency cap, avail=%v err=%v", avail, err)
	}

	// Verify discover_more sends independently of suppressed first_steps.
	u2 := AccountUser{
		ID: uuid.NewString(), Name: "Offer Only", Email: "offer-only@example.com",
		Role: auth.RoleUser, Active: true, EmailVerified: true,
		CreatedAt: now.Add(-80 * time.Hour),
	}
	e.dir.PutUser(u2)
	if _, err := e.store.SaveEmailPreferences(ctx, u2.ID, EmailPreferences{Offers: true, Frequency: "important"}, "account_settings"); err != nil {
		t.Fatal(err)
	}
	supFirst := NewEmailDelivery(u2, "", "first_steps", "First", "Body", "", "", "tutorials", "important", "all", now.Add(-time.Minute))
	supFirst.Status = "suppressed"
	d2 := NewEmailDelivery(u2, "", "discover_more", "Discover", "Offer", "", "", "offers", "important", "free", now.Add(-time.Minute))
	if err := e.store.InsertEmailDeliveries(ctx, []EmailDelivery{supFirst, d2}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.DispatchBatch(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if len(e.sent) != 3 || e.sent[2].To[0] != u2.Email {
		t.Fatalf("expected discover_more to send independently of suppressed first_steps, sent=%d", len(e.sent))
	}
}

func TestOnboardingAndManagementValidationErrors(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	// ListOnboardingStepsReadOnly must not persist missing rows.
	roSteps, err := e.store.ListOnboardingStepsReadOnly(ctx)
	if err != nil || len(roSteps) != 3 {
		t.Fatalf("expected 3 read-only steps, got %d err=%v", len(roSteps), err)
	}
	var persisted int64
	e.db.Model(&EmailOnboardingStep{}).Count(&persisted)
	if persisted != 0 {
		t.Fatalf("ListOnboardingStepsReadOnly mutated DB: %d", persisted)
	}

	steps, err := e.store.ListOnboardingSteps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]EmailOnboardingStep{}
	for _, s := range steps {
		byID[s.ID] = s
	}
	if !byID["discover_more"].SkipPaidSubscribers || !byID["discover_more"].Enabled || byID["discover_more"].MaxAgeHours != 168 {
		t.Fatalf("unexpected discover_more defaults: %+v", byID["discover_more"])
	}

	// 1. maxAgeHours <= delayHours
	badWindow := byID["first_steps"]
	badWindow.MaxAgeHours = 24
	rec := e.request(t, http.MethodPut, "/api/auth/admin/email-onboarding/first_steps", &e.root, badWindow)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for maxAgeHours <= delayHours, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 2. discover_more with skipPaidSubscribers=false
	badDiscover := byID["discover_more"]
	badDiscover.SkipPaidSubscribers = false
	rec = e.request(t, http.MethodPut, "/api/auth/admin/email-onboarding/discover_more", &e.root, badDiscover)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for discover_more skipPaidSubscribers=false, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 3. Unmatched subjectEn / bodyEn
	badBilingual := byID["hello"]
	badBilingual.SubjectEn = "Only English subject"
	badBilingual.BodyEn = ""
	rec = e.request(t, http.MethodPut, "/api/auth/admin/email-onboarding/hello", &e.root, badBilingual)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unmatched subjectEn/bodyEn, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 4. actionLabelEn without actionUrl
	badActionEn := byID["hello"]
	badActionEn.ActionLabel = ""
	badActionEn.ActionURL = ""
	badActionEn.ActionLabelEn = "Open"
	rec = e.request(t, http.MethodPut, "/api/auth/admin/email-onboarding/hello", &e.root, badActionEn)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for actionLabelEn without actionUrl, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 5. Invalid slackInviteUrl cases and valid optional slackInviteUrl
	settings, err := e.store.GetEmailManagementSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, badSlack := range []string{
		"http://join.slack.com/t/abc",
		"https://evil.example.com/t/abc",
		"https://slack.com/t/abc",
		"https://user:pass@join.slack.com/t/abc",
		"https://join.slack.com/t/abc\nfoo",
	} {
		invalid := settings
		invalid.SlackInviteURL = badSlack
		rec = e.request(t, http.MethodPut, "/api/auth/admin/email-management", &e.root, invalid)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid slackInviteUrl %q, got %d (%s)", badSlack, rec.Code, rec.Body.String())
		}
	}

	exp := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	valid := settings
	valid.SlackInviteURL = "https://workspace.slack.com/join/shared_invite/zt-123"
	valid.SlackInviteExpiresAt = &exp
	rec = e.request(t, http.MethodPut, "/api/auth/admin/email-management", &e.root, valid)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid slackInviteUrl, got %d (%s)", rec.Code, rec.Body.String())
	}
	var savedSettings EmailManagementSettings
	if err := json.Unmarshal(rec.Body.Bytes(), &savedSettings); err != nil {
		t.Fatal(err)
	}
	if savedSettings.SlackInviteURL != valid.SlackInviteURL || savedSettings.SlackInviteExpiresAt == nil {
		t.Fatalf("unexpected saved settings: %+v", savedSettings)
	}
}

func TestDefaultOnboardingPresetsAndHandler(t *testing.T) {
	e := newTestEnv(t)

	presets := DefaultOnboardingSteps(time.Now().UTC())
	if len(presets) != 3 {
		t.Fatalf("expected 3 onboarding presets, got %d", len(presets))
	}
	for _, preset := range presets {
		if err := ValidateOnboardingStep(preset); err != nil {
			t.Fatalf("preset %q failed ValidateOnboardingStep: %v", preset.ID, err)
		}
		if strings.TrimSpace(preset.SubjectEn) == "" || strings.TrimSpace(preset.BodyEn) == "" || strings.TrimSpace(preset.ActionLabelEn) == "" {
			t.Fatalf("preset %q missing English fields: %+v", preset.ID, preset)
		}
		if preset.MaxAgeHours <= preset.DelayHours {
			t.Fatalf("preset %q invalid window %d..%d", preset.ID, preset.DelayHours, preset.MaxAgeHours)
		}
	}

	rec := e.request(t, http.MethodGet, "/api/auth/admin/email-onboarding", &e.root, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from GET email-onboarding, got %d (%s)", rec.Code, rec.Body.String())
	}
	var payload struct {
		Steps   []EmailOnboardingStep `json:"steps"`
		Presets []EmailOnboardingStep `json:"presets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Steps) != 3 || len(payload.Presets) != 3 {
		t.Fatalf("expected 3 steps and 3 presets, got %d steps, %d presets", len(payload.Steps), len(payload.Presets))
	}
	if payload.Presets[0].ID != "hello" || payload.Presets[0].MaxAgeHours != 24 || payload.Presets[0].SkipPaidSubscribers {
		t.Fatalf("unexpected hello preset: %+v", payload.Presets[0])
	}
	if payload.Presets[1].ID != "first_steps" || payload.Presets[1].MaxAgeHours != 72 || !payload.Presets[1].SkipPaidSubscribers {
		t.Fatalf("unexpected first_steps preset: %+v", payload.Presets[1])
	}
	if payload.Presets[2].ID != "discover_more" || payload.Presets[2].MaxAgeHours != 168 || !payload.Presets[2].SkipPaidSubscribers || payload.Presets[2].ActionURL != "https://xconnect.svc.plus/panel/subscription" {
		t.Fatalf("unexpected discover_more preset: %+v", payload.Presets[2])
	}
}

func TestEmailManagementOptionalPostalAddress(t *testing.T) {
	s, err := ValidateEmailManagementSettings(EmailManagementSettings{
		CompanyName:   "XWork Technologies LLC",
		PostalAddress: "",
		ContactEmail:  "support@xworktech.com",
		ConsoleURL:    "https://xconnect.svc.plus",
	})
	if err != nil {
		t.Fatalf("expected empty postalAddress to be valid, got: %v", err)
	}
	if got := formatEmailIdentity(s); got != "XWork Technologies LLC · support@xworktech.com" {
		t.Fatalf("unexpected formatted identity: %q", got)
	}
}

func TestOnboardingTestSend(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	rec := e.request(t, http.MethodPost, "/api/auth/admin/email-onboarding/hello/test-send", &e.root, map[string]any{
		"email": "not-an-email",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid email, got %d (%s)", rec.Code, rec.Body.String())
	}

	settings, err := e.store.GetEmailManagementSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	settings.SlackInviteURL = "https://join.slack.com/share/test-invite"
	settings.SlackInviteExpiresAt = &exp
	if _, err := e.store.SaveEmailManagementSettings(ctx, settings, e.root.ID); err != nil {
		t.Fatal(err)
	}

	rec = e.request(t, http.MethodPost, "/api/auth/admin/email-onboarding/hello/test-send", &e.root, map[string]any{
		"email": "156405189@qq.com",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from test-send, got %d (%s)", rec.Code, rec.Body.String())
	}
	if len(e.sent) != 1 {
		t.Fatalf("expected 1 sent test email, got %d", len(e.sent))
	}
	msg := e.sent[0]
	if len(msg.To) != 1 || msg.To[0] != "156405189@qq.com" {
		t.Fatalf("unexpected recipient: %+v", msg.To)
	}
	if !strings.HasPrefix(msg.Subject, "[TEST] ") {
		t.Fatalf("expected [TEST] subject prefix, got %q", msg.Subject)
	}
	if !strings.Contains(msg.PlainBody, "156405189") || !strings.Contains(msg.PlainBody, "https://join.slack.com/share/test-invite") {
		t.Fatalf("expected resolved name and slack_url in plain body, got %q", msg.PlainBody)
	}
	var deliveryCount int64
	if err := e.db.Model(&EmailDelivery{}).Count(&deliveryCount).Error; err != nil {
		t.Fatal(err)
	}
	if deliveryCount != 0 {
		t.Fatalf("expected 0 enqueued deliveries after test-send, got %d", deliveryCount)
	}
}
