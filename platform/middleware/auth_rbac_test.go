package middleware_test

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"foodeli/platform/middleware"
	"foodeli/platform/response"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const testJWTSecret = "super-secret-test-signing-key-32b"

func makeTestClaims(userID uuid.UUID, email, role string, exp time.Time) middleware.JWTClaims {
	return middleware.JWTClaims{
		UserID: userID,
		Email:  email,
		Role:   role,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(exp),
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-1 * time.Minute)),
			NotBefore: jwt.NewNumericDate(time.Now().Add(-1 * time.Minute)),
		},
	}
}

func signHMACToken(t *testing.T, method jwt.SigningMethod, claims middleware.JWTClaims, secret string) string {
	t.Helper()
	tok := jwt.NewWithClaims(method, claims)
	signed, err := tok.SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("failed to sign HMAC token: %v", err)
	}
	return signed
}

func signRSAToken(t *testing.T, claims middleware.JWTClaims) string {
	t.Helper()
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed to generate RSA key: %v", err)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signed, err := tok.SignedString(privKey)
	if err != nil {
		t.Fatalf("failed to sign RSA token: %v", err)
	}
	return signed
}

func signNoneToken(t *testing.T, claims middleware.JWTClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodNone, claims)
	signed, err := tok.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatalf("failed to sign none-alg token: %v", err)
	}
	return signed
}

func decodeResponse(t *testing.T, body []byte) response.Response {
	t.Helper()
	var resp response.Response
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("failed to decode response JSON %q: %v", string(body), err)
	}
	return resp
}

type authEchoPayload struct {
	UserID string `json:"user_id"`
	Email  string `json:"email"`
	Role   string `json:"role"`
}

func newAuthEchoRouter(secret string, extraMiddleware ...gin.HandlerFunc) (*gin.Engine, *bool) {
	handlerCalled := new(bool)
	r := gin.New()
	handlers := make([]gin.HandlerFunc, 0, len(extraMiddleware)+2)
	handlers = append(handlers, middleware.AuthMiddleware(secret))
	handlers = append(handlers, extraMiddleware...)
	handlers = append(handlers, func(c *gin.Context) {
		*handlerCalled = true
		id, okID := middleware.GetUserID(c)
		role, okRole := middleware.GetUserRole(c)
		emailVal, _ := c.Get(middleware.CtxUserEmail)
		email, _ := emailVal.(string)
		if !okID || !okRole {
			c.Status(http.StatusInternalServerError)
			return
		}
		c.JSON(http.StatusOK, authEchoPayload{
			UserID: id.String(),
			Email:  email,
			Role:   role,
		})
	})
	r.GET("/protected", handlers...)
	return r, handlerCalled
}

func TestAuthMiddleware_ValidSources(t *testing.T) {
	userID := uuid.New()
	email := "alice@foodeli.test"
	role := "customer"
	claims := makeTestClaims(userID, email, role, time.Now().Add(15*time.Minute))
	validHS256 := signHMACToken(t, jwt.SigningMethodHS256, claims, testJWTSecret)
	validHS512 := signHMACToken(t, jwt.SigningMethodHS512, claims, testJWTSecret)

	tests := []struct {
		name  string
		setup func() *http.Request
	}{
		{
			name: "Authorization Bearer header",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "Bearer "+validHS256)
				return req
			},
		},
		{
			name: "Authorization lowercase bearer header",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "bearer "+validHS256)
				return req
			},
		},
		{
			name: "Authorization mixed-case BeArEr header",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "BeArEr "+validHS256)
				return req
			},
		},
		{
			name: "Authorization uppercase BEARER header",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "BEARER "+validHS256)
				return req
			},
		},
		{
			name: "HS512 HMAC token accepted",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "Bearer "+validHS512)
				return req
			},
		},
		{
			name: "accessToken cookie fallback",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.AddCookie(&http.Cookie{Name: "accessToken", Value: validHS256})
				return req
			},
		},
		{
			name: "query param token fallback for SSE",
			setup: func() *http.Request {
				return httptest.NewRequest(http.MethodGet, "/protected?token="+validHS256, nil)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, called := newAuthEchoRouter(testJWTSecret)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, tc.setup())

			if w.Code != http.StatusOK {
				t.Fatalf("expected status 200, got %d (body: %s)", w.Code, w.Body.String())
			}
			if !*called {
				t.Fatal("expected next handler to be called")
			}

			var got authEchoPayload
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatalf("failed to decode echo payload: %v", err)
			}
			if got.UserID != userID.String() {
				t.Errorf("expected user_id %s, got %s", userID, got.UserID)
			}
			if got.Email != email {
				t.Errorf("expected email %q, got %q", email, got.Email)
			}
			if got.Role != role {
				t.Errorf("expected role %q, got %q", role, got.Role)
			}
		})
	}
}

func TestAuthMiddleware_Precedence(t *testing.T) {
	headerUserID := uuid.New()
	cookieUserID := uuid.New()
	queryUserID := uuid.New()

	headerTok := signHMACToken(t, jwt.SigningMethodHS256, makeTestClaims(headerUserID, "header@foodeli.test", "admin", time.Now().Add(15*time.Minute)), testJWTSecret)
	cookieTok := signHMACToken(t, jwt.SigningMethodHS256, makeTestClaims(cookieUserID, "cookie@foodeli.test", "staff", time.Now().Add(15*time.Minute)), testJWTSecret)
	queryTok := signHMACToken(t, jwt.SigningMethodHS256, makeTestClaims(queryUserID, "query@foodeli.test", "customer", time.Now().Add(15*time.Minute)), testJWTSecret)
	wrongSecretTok := signHMACToken(t, jwt.SigningMethodHS256, makeTestClaims(uuid.New(), "bad@foodeli.test", "admin", time.Now().Add(15*time.Minute)), "wrong-secret")
	expiredTok := signHMACToken(t, jwt.SigningMethodHS256, makeTestClaims(uuid.New(), "exp@foodeli.test", "admin", time.Now().Add(-5*time.Minute)), testJWTSecret)

	tests := []struct {
		name           string
		setup          func() *http.Request
		expectedStatus int
		expectedUserID string
		expectedMsg    string
	}{
		{
			name: "valid header overrides valid cookie and query",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected?token="+queryTok, nil)
				req.Header.Set("Authorization", "Bearer "+headerTok)
				req.AddCookie(&http.Cookie{Name: "accessToken", Value: cookieTok})
				return req
			},
			expectedStatus: http.StatusOK,
			expectedUserID: headerUserID.String(),
		},
		{
			name: "valid cookie overrides valid query when header missing",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected?token="+queryTok, nil)
				req.AddCookie(&http.Cookie{Name: "accessToken", Value: cookieTok})
				return req
			},
			expectedStatus: http.StatusOK,
			expectedUserID: cookieUserID.String(),
		},
		{
			name: "invalid token in header does NOT fall back to valid cookie or query",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected?token="+queryTok, nil)
				req.Header.Set("Authorization", "Bearer "+wrongSecretTok)
				req.AddCookie(&http.Cookie{Name: "accessToken", Value: cookieTok})
				return req
			},
			expectedStatus: http.StatusUnauthorized,
			expectedMsg:    "Invalid or expired token",
		},
		{
			name: "malformed header does NOT fall back to valid cookie or query",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected?token="+queryTok, nil)
				req.Header.Set("Authorization", "Basic abc")
				req.AddCookie(&http.Cookie{Name: "accessToken", Value: cookieTok})
				return req
			},
			expectedStatus: http.StatusUnauthorized,
			expectedMsg:    "Authorization format must be 'Bearer <token>'",
		},
		{
			name: "empty Bearer header does NOT fall back to valid cookie or query",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected?token="+queryTok, nil)
				req.Header.Set("Authorization", "Bearer ")
				req.AddCookie(&http.Cookie{Name: "accessToken", Value: cookieTok})
				return req
			},
			expectedStatus: http.StatusUnauthorized,
			expectedMsg:    "Invalid or expired token",
		},
		{
			name: "invalid cookie does NOT fall back to valid query when header missing",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected?token="+queryTok, nil)
				req.AddCookie(&http.Cookie{Name: "accessToken", Value: expiredTok})
				return req
			},
			expectedStatus: http.StatusUnauthorized,
			expectedMsg:    "Invalid or expired token",
		},
		{
			name: "empty accessToken cookie falls back to valid query",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected?token="+queryTok, nil)
				req.AddCookie(&http.Cookie{Name: "accessToken", Value: ""})
				return req
			},
			expectedStatus: http.StatusOK,
			expectedUserID: queryUserID.String(),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, called := newAuthEchoRouter(testJWTSecret)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, tc.setup())

			if w.Code != tc.expectedStatus {
				t.Fatalf("expected status %d, got %d (body: %s)", tc.expectedStatus, w.Code, w.Body.String())
			}

			if tc.expectedStatus == http.StatusOK {
				if !*called {
					t.Fatal("expected next handler to be called")
				}
				var got authEchoPayload
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
					t.Fatalf("failed to decode echo payload: %v", err)
				}
				if got.UserID != tc.expectedUserID {
					t.Errorf("expected user_id %s, got %s", tc.expectedUserID, got.UserID)
				}
				return
			}

			if *called {
				t.Fatal("expected request to be aborted before next handler")
			}
			resp := decodeResponse(t, w.Body.Bytes())
			if resp.Success {
				t.Error("expected response.success to be false")
			}
			if resp.Error == nil {
				t.Fatal("expected response.error to be non-nil")
			}
			if resp.Error.Code != "UNAUTHORIZED" {
				t.Errorf("expected error code UNAUTHORIZED, got %q", resp.Error.Code)
			}
			if resp.Error.Message != tc.expectedMsg {
				t.Errorf("expected error message %q, got %q", tc.expectedMsg, resp.Error.Message)
			}
		})
	}
}

func TestAuthMiddleware_InvalidTokensAndHeaders(t *testing.T) {
	baseClaims := makeTestClaims(uuid.New(), "user@foodeli.test", "customer", time.Now().Add(15*time.Minute))
	validTok := signHMACToken(t, jwt.SigningMethodHS256, baseClaims, testJWTSecret)

	expiredClaims := makeTestClaims(uuid.New(), "exp@foodeli.test", "customer", time.Now().Add(-1*time.Minute))
	expiredTok := signHMACToken(t, jwt.SigningMethodHS256, expiredClaims, testJWTSecret)

	futureClaims := middleware.JWTClaims{
		UserID: uuid.New(),
		Email:  "future@foodeli.test",
		Role:   "customer",
		RegisteredClaims: jwt.RegisteredClaims{
			NotBefore: jwt.NewNumericDate(time.Now().Add(10 * time.Minute)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(30 * time.Minute)),
		},
	}
	notYetValidTok := signHMACToken(t, jwt.SigningMethodHS256, futureClaims, testJWTSecret)

	wrongSecretTok := signHMACToken(t, jwt.SigningMethodHS256, baseClaims, "completely-different-secret")
	noneAlgTok := signNoneToken(t, baseClaims)
	rsaAlgTok := signRSAToken(t, baseClaims)

	// Tamper with the payload segment while keeping the original signature.
	parts := strings.Split(validTok, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT segments, got %d", len(parts))
	}
	tamperedPayload := parts[1]
	if tamperedPayload[len(tamperedPayload)-1] == 'A' {
		tamperedPayload = tamperedPayload[:len(tamperedPayload)-1] + "B"
	} else {
		tamperedPayload = tamperedPayload[:len(tamperedPayload)-1] + "A"
	}
	tamperedTok := parts[0] + "." + tamperedPayload + "." + parts[2]

	tests := []struct {
		name        string
		setup       func() *http.Request
		expectedMsg string
	}{
		{
			name: "missing credentials entirely",
			setup: func() *http.Request {
				return httptest.NewRequest(http.MethodGet, "/protected", nil)
			},
			expectedMsg: "Authorization header is required",
		},
		{
			name: "expired token in Authorization header",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "Bearer "+expiredTok)
				return req
			},
			expectedMsg: "Invalid or expired token",
		},
		{
			name: "expired token in cookie",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.AddCookie(&http.Cookie{Name: "accessToken", Value: expiredTok})
				return req
			},
			expectedMsg: "Invalid or expired token",
		},
		{
			name: "expired token in query param",
			setup: func() *http.Request {
				return httptest.NewRequest(http.MethodGet, "/protected?token="+expiredTok, nil)
			},
			expectedMsg: "Invalid or expired token",
		},
		{
			name: "not-yet-valid token (nbf in future)",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "Bearer "+notYetValidTok)
				return req
			},
			expectedMsg: "Invalid or expired token",
		},
		{
			name: "wrong signing secret",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "Bearer "+wrongSecretTok)
				return req
			},
			expectedMsg: "Invalid or expired token",
		},
		{
			name: "tampered JWT payload",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "Bearer "+tamperedTok)
				return req
			},
			expectedMsg: "Invalid or expired token",
		},
		{
			name: "algorithm mismatch SigningMethodNone",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "Bearer "+noneAlgTok)
				return req
			},
			expectedMsg: "Invalid or expired token",
		},
		{
			name: "algorithm mismatch non-HMAC RS256",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "Bearer "+rsaAlgTok)
				return req
			},
			expectedMsg: "Invalid or expired token",
		},
		{
			name: "malformed header Basic scheme",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "Basic abc")
				return req
			},
			expectedMsg: "Authorization format must be 'Bearer <token>'",
		},
		{
			name: "malformed header Bearer without space or token",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "Bearer")
				return req
			},
			expectedMsg: "Authorization format must be 'Bearer <token>'",
		},
		{
			name: "malformed header missing space between Bearer and token",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "Bearer"+validTok)
				return req
			},
			expectedMsg: "Authorization format must be 'Bearer <token>'",
		},
		{
			name: "malformed header empty token after Bearer space",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "Bearer ")
				return req
			},
			expectedMsg: "Invalid or expired token",
		},
		{
			name: "malformed header extra spaces before token",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "Bearer   "+validTok)
				return req
			},
			expectedMsg: "Invalid or expired token",
		},
		{
			name: "malformed header non-JWT garbage token",
			setup: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				req.Header.Set("Authorization", "Bearer not-a-jwt-at-all")
				return req
			},
			expectedMsg: "Invalid or expired token",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, called := newAuthEchoRouter(testJWTSecret)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, tc.setup())

			if w.Code != http.StatusUnauthorized {
				t.Fatalf("expected status 401, got %d (body: %s)", w.Code, w.Body.String())
			}
			if *called {
				t.Fatal("expected request to be aborted before next handler")
			}

			resp := decodeResponse(t, w.Body.Bytes())
			if resp.Success {
				t.Error("expected response.success to be false")
			}
			if resp.Error == nil {
				t.Fatal("expected response.error to be non-nil")
			}
			if resp.Error.Code != "UNAUTHORIZED" {
				t.Errorf("expected error code UNAUTHORIZED, got %q", resp.Error.Code)
			}
			if resp.Error.Message != tc.expectedMsg {
				t.Errorf("expected error message %q, got %q", tc.expectedMsg, resp.Error.Message)
			}
		})
	}
}

func TestRequireRole(t *testing.T) {
	tests := []struct {
		name           string
		setRole        bool
		roleValue      interface{}
		allowedRoles   []string
		expectedStatus int
		expectedCode   string
		expectedMsg    string
		expectNext     bool
	}{
		{
			name:           "single allowed role matches",
			setRole:        true,
			roleValue:      "admin",
			allowedRoles:   []string{"admin"},
			expectedStatus: http.StatusOK,
			expectNext:     true,
		},
		{
			name:           "multiple allowed roles matches first",
			setRole:        true,
			roleValue:      "admin",
			allowedRoles:   []string{"admin", "staff", "courier"},
			expectedStatus: http.StatusOK,
			expectNext:     true,
		},
		{
			name:           "multiple allowed roles matches middle",
			setRole:        true,
			roleValue:      "staff",
			allowedRoles:   []string{"admin", "staff", "courier"},
			expectedStatus: http.StatusOK,
			expectNext:     true,
		},
		{
			name:           "multiple allowed roles matches last",
			setRole:        true,
			roleValue:      "courier",
			allowedRoles:   []string{"admin", "staff", "courier"},
			expectedStatus: http.StatusOK,
			expectNext:     true,
		},
		{
			name:           "forbidden role",
			setRole:        true,
			roleValue:      "customer",
			allowedRoles:   []string{"admin", "staff"},
			expectedStatus: http.StatusForbidden,
			expectedCode:   "FORBIDDEN",
			expectedMsg:    "You do not have permission to access this resource",
			expectNext:     false,
		},
		{
			name:           "role check is case-sensitive",
			setRole:        true,
			roleValue:      "ADMIN",
			allowedRoles:   []string{"admin"},
			expectedStatus: http.StatusForbidden,
			expectedCode:   "FORBIDDEN",
			expectedMsg:    "You do not have permission to access this resource",
			expectNext:     false,
		},
		{
			name:           "empty allowed roles denies authenticated user",
			setRole:        true,
			roleValue:      "admin",
			allowedRoles:   nil,
			expectedStatus: http.StatusForbidden,
			expectedCode:   "FORBIDDEN",
			expectedMsg:    "You do not have permission to access this resource",
			expectNext:     false,
		},
		{
			name:           "empty string role in context returns 403 when not allowed",
			setRole:        true,
			roleValue:      "",
			allowedRoles:   []string{"admin"},
			expectedStatus: http.StatusForbidden,
			expectedCode:   "FORBIDDEN",
			expectedMsg:    "You do not have permission to access this resource",
			expectNext:     false,
		},
		{
			name:           "missing role in context returns 401",
			setRole:        false,
			allowedRoles:   []string{"admin"},
			expectedStatus: http.StatusUnauthorized,
			expectedCode:   "UNAUTHORIZED",
			expectedMsg:    "Authentication required",
			expectNext:     false,
		},
		{
			name:           "wrong type role in context returns 401",
			setRole:        true,
			roleValue:      42,
			allowedRoles:   []string{"admin"},
			expectedStatus: http.StatusUnauthorized,
			expectedCode:   "UNAUTHORIZED",
			expectedMsg:    "Authentication required",
			expectNext:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			r := gin.New()
			r.GET("/rbac",
				func(c *gin.Context) {
					if tc.setRole {
						c.Set(middleware.CtxUserRoleKey, tc.roleValue)
					}
					c.Next()
				},
				middleware.RequireRole(tc.allowedRoles...),
				func(c *gin.Context) {
					called = true
					c.Status(http.StatusOK)
				},
			)

			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/rbac", nil)
			r.ServeHTTP(w, req)

			if w.Code != tc.expectedStatus {
				t.Fatalf("expected status %d, got %d (body: %s)", tc.expectedStatus, w.Code, w.Body.String())
			}
			if called != tc.expectNext {
				t.Fatalf("expected next handler called=%v, got %v", tc.expectNext, called)
			}

			if !tc.expectNext {
				resp := decodeResponse(t, w.Body.Bytes())
				if resp.Success {
					t.Error("expected response.success to be false")
				}
				if resp.Error == nil {
					t.Fatal("expected response.error to be non-nil")
				}
				if resp.Error.Code != tc.expectedCode {
					t.Errorf("expected error code %q, got %q", tc.expectedCode, resp.Error.Code)
				}
				if resp.Error.Message != tc.expectedMsg {
					t.Errorf("expected error message %q, got %q", tc.expectedMsg, resp.Error.Message)
				}
			}
		})
	}
}

func TestGetUserID(t *testing.T) {
	validID := uuid.New()

	tests := []struct {
		name   string
		set    bool
		val    interface{}
		wantID uuid.UUID
		wantOK bool
	}{
		{
			name:   "valid uuid.UUID",
			set:    true,
			val:    validID,
			wantID: validID,
			wantOK: true,
		},
		{
			name:   "missing key",
			set:    false,
			wantID: uuid.Nil,
			wantOK: false,
		},
		{
			name:   "wrong type string UUID",
			set:    true,
			val:    validID.String(),
			wantID: uuid.Nil,
			wantOK: false,
		},
		{
			name:   "wrong type int",
			set:    true,
			val:    12345,
			wantID: uuid.Nil,
			wantOK: false,
		},
		{
			name:   "nil value",
			set:    true,
			val:    nil,
			wantID: uuid.Nil,
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			if tc.set {
				c.Set(middleware.CtxUserIDKey, tc.val)
			}

			gotID, gotOK := middleware.GetUserID(c)
			if gotOK != tc.wantOK {
				t.Errorf("expected ok=%v, got %v", tc.wantOK, gotOK)
			}
			if gotID != tc.wantID {
				t.Errorf("expected id=%v, got %v", tc.wantID, gotID)
			}
		})
	}
}

func TestGetUserRole(t *testing.T) {
	tests := []struct {
		name     string
		set      bool
		val      interface{}
		wantRole string
		wantOK   bool
	}{
		{
			name:     "valid role string",
			set:      true,
			val:      "admin",
			wantRole: "admin",
			wantOK:   true,
		},
		{
			name:     "empty role string",
			set:      true,
			val:      "",
			wantRole: "",
			wantOK:   true,
		},
		{
			name:     "missing key",
			set:      false,
			wantRole: "",
			wantOK:   false,
		},
		{
			name:     "wrong type int",
			set:      true,
			val:      99,
			wantRole: "",
			wantOK:   false,
		},
		{
			name:     "wrong type uuid.UUID",
			set:      true,
			val:      uuid.New(),
			wantRole: "",
			wantOK:   false,
		},
		{
			name:     "nil value",
			set:      true,
			val:      nil,
			wantRole: "",
			wantOK:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			if tc.set {
				c.Set(middleware.CtxUserRoleKey, tc.val)
			}

			gotRole, gotOK := middleware.GetUserRole(c)
			if gotOK != tc.wantOK {
				t.Errorf("expected ok=%v, got %v", tc.wantOK, gotOK)
			}
			if gotRole != tc.wantRole {
				t.Errorf("expected role=%q, got %q", tc.wantRole, gotRole)
			}
		})
	}
}

func TestAuthAndRBAC_ConcurrencyStress(t *testing.T) {
	r := gin.New()
	r.GET("/admin",
		middleware.AuthMiddleware(testJWTSecret),
		middleware.RequireRole("admin", "manager"),
		func(c *gin.Context) {
			id, okID := middleware.GetUserID(c)
			role, okRole := middleware.GetUserRole(c)
			emailVal, _ := c.Get(middleware.CtxUserEmail)
			email, _ := emailVal.(string)
			if !okID || !okRole {
				c.Status(http.StatusInternalServerError)
				return
			}
			c.JSON(http.StatusOK, authEchoPayload{
				UserID: id.String(),
				Email:  email,
				Role:   role,
			})
		},
	)

	const numRequests = 200
	type stressCase struct {
		req            *http.Request
		expectedStatus int
		expectedUserID string
		expectedEmail  string
		expectedRole   string
	}

	cases := make([]stressCase, numRequests)
	for i := 0; i < numRequests; i++ {
		uid := uuid.New()
		email := "user-" + uid.String()[:8] + "@foodeli.test"

		switch i % 8 {
		case 0: // valid header, allowed admin
			tok := signHMACToken(t, jwt.SigningMethodHS256, makeTestClaims(uid, email, "admin", time.Now().Add(15*time.Minute)), testJWTSecret)
			req := httptest.NewRequest(http.MethodGet, "/admin", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			cases[i] = stressCase{req: req, expectedStatus: http.StatusOK, expectedUserID: uid.String(), expectedEmail: email, expectedRole: "admin"}
		case 1: // valid cookie, allowed manager
			tok := signHMACToken(t, jwt.SigningMethodHS256, makeTestClaims(uid, email, "manager", time.Now().Add(15*time.Minute)), testJWTSecret)
			req := httptest.NewRequest(http.MethodGet, "/admin", nil)
			req.AddCookie(&http.Cookie{Name: "accessToken", Value: tok})
			cases[i] = stressCase{req: req, expectedStatus: http.StatusOK, expectedUserID: uid.String(), expectedEmail: email, expectedRole: "manager"}
		case 2: // valid query param, allowed admin
			tok := signHMACToken(t, jwt.SigningMethodHS256, makeTestClaims(uid, email, "admin", time.Now().Add(15*time.Minute)), testJWTSecret)
			req := httptest.NewRequest(http.MethodGet, "/admin?token="+tok, nil)
			cases[i] = stressCase{req: req, expectedStatus: http.StatusOK, expectedUserID: uid.String(), expectedEmail: email, expectedRole: "admin"}
		case 3: // valid token, forbidden role
			tok := signHMACToken(t, jwt.SigningMethodHS256, makeTestClaims(uid, email, "customer", time.Now().Add(15*time.Minute)), testJWTSecret)
			req := httptest.NewRequest(http.MethodGet, "/admin", nil)
			req.Header.Set("Authorization", "bearer "+tok)
			cases[i] = stressCase{req: req, expectedStatus: http.StatusForbidden}
		case 4: // expired token
			tok := signHMACToken(t, jwt.SigningMethodHS256, makeTestClaims(uid, email, "admin", time.Now().Add(-5*time.Minute)), testJWTSecret)
			req := httptest.NewRequest(http.MethodGet, "/admin", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			cases[i] = stressCase{req: req, expectedStatus: http.StatusUnauthorized}
		case 5: // wrong signing secret
			tok := signHMACToken(t, jwt.SigningMethodHS256, makeTestClaims(uid, email, "admin", time.Now().Add(15*time.Minute)), "wrong-secret")
			req := httptest.NewRequest(http.MethodGet, "/admin", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			cases[i] = stressCase{req: req, expectedStatus: http.StatusUnauthorized}
		case 6: // alg:none attack
			tok := signNoneToken(t, makeTestClaims(uid, email, "admin", time.Now().Add(15*time.Minute)))
			req := httptest.NewRequest(http.MethodGet, "/admin", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			cases[i] = stressCase{req: req, expectedStatus: http.StatusUnauthorized}
		case 7: // missing credentials
			req := httptest.NewRequest(http.MethodGet, "/admin", nil)
			cases[i] = stressCase{req: req, expectedStatus: http.StatusUnauthorized}
		}
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(numRequests)

	for i := 0; i < numRequests; i++ {
		idx := i
		sc := cases[idx]
		go func() {
			defer wg.Done()
			<-start

			w := httptest.NewRecorder()
			r.ServeHTTP(w, sc.req)

			if w.Code != sc.expectedStatus {
				t.Errorf("request %d: expected status %d, got %d (body: %s)", idx, sc.expectedStatus, w.Code, w.Body.String())
				return
			}
			if sc.expectedStatus == http.StatusOK {
				var got authEchoPayload
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
					t.Errorf("request %d: failed to decode response: %v", idx, err)
					return
				}
				if got.UserID != sc.expectedUserID || got.Email != sc.expectedEmail || got.Role != sc.expectedRole {
					t.Errorf("request %d: context mismatch: got (%s, %s, %s), want (%s, %s, %s)",
						idx, got.UserID, got.Email, got.Role,
						sc.expectedUserID, sc.expectedEmail, sc.expectedRole)
				}
			}
		}()
	}

	close(start)
	wg.Wait()
}
