package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

func signTestEdDSA(t *testing.T, kid string, priv ed25519.PrivateKey, userID, email string, roles []string) string {
	t.Helper()
	claims := Claims{
		UserID: userID,
		Email:  email,
		Roles:  roles,
		MFA:    true,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   userID,
			Issuer:    "xcontrol-account",
			Audience:  []string{"xcontrol-access"},
			NotBefore: jwt.NewNumericDate(time.Now().Add(-time.Minute)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

type mapUserReader map[string]*UserInfo

func (m mapUserReader) LookupUserByID(_ context.Context, userID string) (*UserInfo, error) {
	u, ok := m[userID]
	if !ok {
		return nil, context.DeadlineExceeded
	}
	return u, nil
}

func TestOfflineJWKSAndHS256Verification(t *testing.T) {
	pub1, priv1, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub2, priv2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	jwksHits := 0
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jwksHits++
		keys := []JWK{{
			KeyType:   "OKP",
			Curve:     "Ed25519",
			Algorithm: "EdDSA",
			Use:       "sig",
			KeyID:     "accounts-jwt-202611",
			X:         base64.RawURLEncoding.EncodeToString(pub1),
		}}
		if jwksHits >= 2 {
			keys = append(keys, JWK{
				KeyType:   "OKP",
				Curve:     "Ed25519",
				Algorithm: "EdDSA",
				Use:       "sig",
				KeyID:     "accounts-jwt-202612",
				X:         base64.RawURLEncoding.EncodeToString(pub2),
			})
		}
		_ = json.NewEncoder(w).Encode(JWKS{Keys: keys})
	}))
	defer jwksSrv.Close()

	verifier := NewVerifier(VerifierConfig{
		JWKSURL:       jwksSrv.URL,
		AccessSecret:  "hs256-fallback",
		InternalToken: "internal-secret-token",
		CacheTTL:      time.Minute,
		RefreshMinGap: time.Millisecond,
	})

	tok1 := signTestEdDSA(t, "accounts-jwt-202611", priv1, "user-1", "alice@example.test", []string{"user"})
	claims1, err := verifier.ValidateAccessToken(t.Context(), tok1)
	if err != nil || claims1.UserID != "user-1" {
		t.Fatalf("expected EdDSA token 1 valid, claims=%#v err=%v", claims1, err)
	}

	time.Sleep(5 * time.Millisecond)
	tok2 := signTestEdDSA(t, "accounts-jwt-202612", priv2, "user-2", "bob@example.test", []string{"root"})
	claims2, err := verifier.ValidateAccessToken(t.Context(), tok2)
	if err != nil || claims2.UserID != "user-2" {
		t.Fatalf("expected rotated EdDSA token 2 valid after JWKS refresh, claims=%#v err=%v", claims2, err)
	}

	hsTok := jwt.NewWithClaims(jwt.SigningMethodHS256, Claims{
		UserID: "user-hs",
		Roles:  []string{"admin"},
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})
	hsSigned, _ := hsTok.SignedString([]byte("hs256-fallback"))
	hsClaims, err := verifier.ValidateAccessToken(t.Context(), hsSigned)
	if err != nil || hsClaims.UserID != "user-hs" {
		t.Fatalf("expected HS256 fallback valid, claims=%#v err=%v", hsClaims, err)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/internal", verifier.InternalAuthMiddleware(), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	recBad := httptest.NewRecorder()
	reqBad := httptest.NewRequest(http.MethodPost, "/internal", nil)
	reqBad.Header.Set("X-Internal-Service-Token", "wrong")
	r.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong internal token, got %d", recBad.Code)
	}
	recOK := httptest.NewRecorder()
	reqOK := httptest.NewRequest(http.MethodPost, "/internal", nil)
	reqOK.Header.Set("X-Internal-Service-Token", "internal-secret-token")
	r.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid internal token, got %d", recOK.Code)
	}
}

func TestRequireEmailRootAndSuspendedUser(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	reader := mapUserReader{
		"root-1":      {ID: "root-1", Email: "root@example.test", Role: RoleRoot, Active: true},
		"admin-1":     {ID: "admin-1", Email: "admin@example.test", Role: RoleAdmin, Active: true},
		"user-1":      {ID: "user-1", Email: "user@example.test", Role: RoleUser, Active: true},
		"suspended-1": {ID: "suspended-1", Email: "susp@example.test", Role: RoleRoot, Active: true, Suspended: true},
	}
	v := NewVerifier(VerifierConfig{
		StaticEd25519: map[string]ed25519.PublicKey{"k1": pub},
		UserReader:    reader,
	})

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/root-only", v.AuthMiddleware(), func(c *gin.Context) {
		if _, ok := v.RequireEmailRoot(c); !ok {
			return
		}
		c.Status(http.StatusOK)
	})

	cases := []struct {
		id     string
		roles  []string
		status int
	}{
		{"root-1", []string{RoleRoot}, http.StatusOK},
		{"admin-1", []string{RoleAdmin}, http.StatusForbidden},
		{"user-1", []string{RoleUser}, http.StatusForbidden},
		{"suspended-1", []string{RoleRoot}, http.StatusForbidden},
		{"missing", []string{RoleRoot}, http.StatusUnauthorized},
	}
	for _, tc := range cases {
		tok := signTestEdDSA(t, "k1", priv, tc.id, tc.id+"@example.test", tc.roles)
		req := httptest.NewRequest(http.MethodGet, "/root-only", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("id=%s got status %d, want %d (body=%s)", tc.id, rec.Code, tc.status, rec.Body.String())
		}
	}
}
