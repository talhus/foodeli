package response_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"foodeli/platform/response"

	"github.com/gin-gonic/gin"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func newTestContext() (*gin.Context, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	return c, w
}

func decodeRawJSON(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("failed to unmarshal JSON body %q: %v", string(body), err)
	}
	return m
}

func TestSuccess(t *testing.T) {
	type payload struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}

	tests := []struct {
		name           string
		statusCode     int
		data           any
		wantHasDataKey bool
		wantData       any
	}{
		{
			name:           "200 OK with struct data",
			statusCode:     http.StatusOK,
			data:           payload{ID: "ord-1", Name: "Margherita"},
			wantHasDataKey: true,
			wantData: map[string]any{
				"id":   "ord-1",
				"name": "Margherita",
			},
		},
		{
			name:           "201 Created with map data",
			statusCode:     http.StatusCreated,
			data:           map[string]any{"order_id": "123", "total": float64(45)},
			wantHasDataKey: true,
			wantData:       map[string]any{"order_id": "123", "total": float64(45)},
		},
		{
			name:           "200 OK with slice data",
			statusCode:     http.StatusOK,
			data:           []string{"pizza", "burger"},
			wantHasDataKey: true,
			wantData:       []any{"pizza", "burger"},
		},
		{
			name:           "200 OK with nil data omits data field",
			statusCode:     http.StatusOK,
			data:           nil,
			wantHasDataKey: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, w := newTestContext()

			response.Success(c, tc.statusCode, tc.data)

			if w.Code != tc.statusCode {
				t.Errorf("status = %d, want %d", w.Code, tc.statusCode)
			}
			if ct := w.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
				t.Errorf("Content-Type = %q, want %q", ct, "application/json; charset=utf-8")
			}

			raw := decodeRawJSON(t, w.Body.Bytes())
			successVal, ok := raw["success"].(bool)
			if !ok || !successVal {
				t.Errorf("success = %#v, want true", raw["success"])
			}
			if _, hasErr := raw["error"]; hasErr {
				t.Errorf("expected error key to be omitted, got %#v", raw["error"])
			}

			gotData, hasData := raw["data"]
			if hasData != tc.wantHasDataKey {
				t.Fatalf("has data key = %v, want %v (body: %s)", hasData, tc.wantHasDataKey, w.Body.String())
			}
			if tc.wantHasDataKey && !reflect.DeepEqual(gotData, tc.wantData) {
				t.Errorf("data = %#v, want %#v", gotData, tc.wantData)
			}
		})
	}
}

func assertErrorResponse(t *testing.T, w *httptest.ResponseRecorder, wantStatus int, wantCode, wantMsg string) {
	t.Helper()

	if w.Code != wantStatus {
		t.Errorf("status = %d, want %d", w.Code, wantStatus)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want %q", ct, "application/json; charset=utf-8")
	}

	raw := decodeRawJSON(t, w.Body.Bytes())
	successVal, ok := raw["success"].(bool)
	if !ok || successVal {
		t.Errorf("success = %#v, want false", raw["success"])
	}
	if _, hasData := raw["data"]; hasData {
		t.Errorf("expected data key to be omitted, got %#v", raw["data"])
	}

	errObj, ok := raw["error"].(map[string]any)
	if !ok {
		t.Fatalf("error = %#v, want JSON object", raw["error"])
	}
	if gotCode := errObj["code"]; gotCode != wantCode {
		t.Errorf("error.code = %#v, want %q", gotCode, wantCode)
	}
	if gotMsg := errObj["message"]; gotMsg != wantMsg {
		t.Errorf("error.message = %#v, want %q", gotMsg, wantMsg)
	}

	var env response.Response
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("failed to unmarshal into response.Response: %v", err)
	}
	if env.Success {
		t.Errorf("env.Success = true, want false")
	}
	if env.Data != nil {
		t.Errorf("env.Data = %#v, want nil", env.Data)
	}
	if env.Error == nil {
		t.Fatalf("env.Error = nil, want non-nil")
	}
	if env.Error.Code != wantCode || env.Error.Message != wantMsg {
		t.Errorf("env.Error = %+v, want {Code:%q Message:%q}", *env.Error, wantCode, wantMsg)
	}
}

func TestError(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		code       string
		message    string
	}{
		{
			name:       "custom 422 validation error",
			statusCode: http.StatusUnprocessableEntity,
			code:       "VALIDATION_FAILED",
			message:    "email is invalid",
		},
		{
			name:       "custom 503 service unavailable",
			statusCode: http.StatusServiceUnavailable,
			code:       "SERVICE_UNAVAILABLE",
			message:    "database unreachable",
		},
		{
			name:       "custom 418 with empty message",
			statusCode: http.StatusTeapot,
			code:       "TEAPOT",
			message:    "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, w := newTestContext()

			response.Error(c, tc.statusCode, tc.code, tc.message)

			assertErrorResponse(t, w, tc.statusCode, tc.code, tc.message)
		})
	}
}

func TestErrorHelpers(t *testing.T) {
	tests := []struct {
		name       string
		fn         func(c *gin.Context, message string)
		message    string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "BadRequest",
			fn:         response.BadRequest,
			message:    "invalid request body",
			wantStatus: http.StatusBadRequest,
			wantCode:   "BAD_REQUEST",
		},
		{
			name:       "Unauthorized",
			fn:         response.Unauthorized,
			message:    "missing or invalid token",
			wantStatus: http.StatusUnauthorized,
			wantCode:   "UNAUTHORIZED",
		},
		{
			name:       "Forbidden",
			fn:         response.Forbidden,
			message:    "insufficient permissions",
			wantStatus: http.StatusForbidden,
			wantCode:   "FORBIDDEN",
		},
		{
			name:       "NotFound",
			fn:         response.NotFound,
			message:    "resource not found",
			wantStatus: http.StatusNotFound,
			wantCode:   "NOT_FOUND",
		},
		{
			name:       "Conflict",
			fn:         response.Conflict,
			message:    "email already exists",
			wantStatus: http.StatusConflict,
			wantCode:   "CONFLICT",
		},
		{
			name:       "InternalServerError",
			fn:         response.InternalServerError,
			message:    "unexpected server error",
			wantStatus: http.StatusInternalServerError,
			wantCode:   "INTERNAL_SERVER_ERROR",
		},
		{
			name:       "TooManyRequests",
			fn:         response.TooManyRequests,
			message:    "rate limit exceeded",
			wantStatus: http.StatusTooManyRequests,
			wantCode:   "TOO_MANY_REQUESTS",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, w := newTestContext()

			tc.fn(c, tc.message)

			assertErrorResponse(t, w, tc.wantStatus, tc.wantCode, tc.message)
		})
	}
}
