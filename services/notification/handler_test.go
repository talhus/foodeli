package notification

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"foodeli/platform/middleware"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type sseResponseWriter struct {
	mu          sync.Mutex
	header      http.Header
	body        bytes.Buffer
	status      int
	flushes     int
	flushSignal chan struct{}
	closeCh     chan bool
}

func newSSEResponseWriter() *sseResponseWriter {
	return &sseResponseWriter{
		header:      make(http.Header),
		status:      http.StatusOK,
		flushSignal: make(chan struct{}, 32),
		closeCh:     make(chan bool),
	}
}

func (w *sseResponseWriter) Header() http.Header {
	return w.header
}

func (w *sseResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.Write(p)
}

func (w *sseResponseWriter) WriteHeader(statusCode int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.status = statusCode
}

func (w *sseResponseWriter) Flush() {
	w.mu.Lock()
	w.flushes++
	w.mu.Unlock()
	select {
	case w.flushSignal <- struct{}{}:
	default:
	}
}

func (w *sseResponseWriter) CloseNotify() <-chan bool {
	return w.closeCh
}

func (w *sseResponseWriter) bodyString() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.String()
}

// readSSEEvent reads a single SSE event block (terminated by a blank line).
func readSSEEvent(scanner *bufio.Scanner) (event, data string, ok bool) {
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if event != "" || data != "" {
				return event, data, true
			}
			continue
		}
		if strings.HasPrefix(line, "event:") {
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
	}
	return event, data, false
}

// ======================================================================
// HUB TESTS
// ======================================================================

func TestHandler_Stream_Unauthorized(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name     string
		setupCtx func(c *gin.Context)
	}{
		{
			name:     "missing userID in context",
			setupCtx: func(c *gin.Context) {},
		},
		{
			name: "wrong type for userID in context",
			setupCtx: func(c *gin.Context) {
				c.Set(middleware.CtxUserIDKey, "not-a-uuid")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hub := NewHub()
			handler := NewHandler(hub)

			router := gin.New()
			api := router.Group("/")
			handler.RegisterRoutes(api, func(c *gin.Context) {
				tc.setupCtx(c)
				c.Next()
			})

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/notifications/stream", nil)
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnauthorized)
			}

			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("failed to decode JSON response: %v", err)
			}
			if body["error"] != "unauthorized" {
				t.Fatalf("error = %q, want %q", body["error"], "unauthorized")
			}
			if got := totalUsers(hub); got != 0 {
				t.Fatalf("expected 0 registered clients, got %d", got)
			}
		})
	}
}

func TestHandler_Stream_SSELifecycle(t *testing.T) {
	gin.SetMode(gin.TestMode)

	hub := NewHub()
	handler := NewHandler(hub)
	userID := uuid.New()

	router := gin.New()
	api := router.Group("/")
	handler.RegisterRoutes(api, func(c *gin.Context) {
		c.Set(middleware.CtxUserIDKey, userID)
		c.Next()
	})

	srv := httptest.NewServer(router)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/notifications/stream", nil)
	if err != nil {
		t.Fatalf("failed to build request: %v", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want %q", ct, "text/event-stream")
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("Cache-Control = %q, want %q", cc, "no-cache")
	}

	scanner := bufio.NewScanner(resp.Body)

	// 1. Initial connected event.
	evt, data, ok := readSSEEvent(scanner)
	if !ok {
		t.Fatal("failed to read initial connected SSE event")
	}
	if evt != "connected" || data != "connected" {
		t.Fatalf("initial event = (%q, %q), want (\"connected\", \"connected\")", evt, data)
	}

	if exists, cnt := clientCount(hub, userID); !exists || cnt != 1 {
		t.Fatalf("expected user registered with 1 channel, got exists=%v count=%d", exists, cnt)
	}

	// 2. Pushed message event.
	payload := `{"type":"order.created","order_id":"12345678"}`
	hub.SendToUser(userID, []byte(payload))

	evt, data, ok = readSSEEvent(scanner)
	if !ok {
		t.Fatal("failed to read pushed message SSE event")
	}
	if evt != "message" || data != payload {
		t.Fatalf("message event = (%q, %q), want (\"message\", %q)", evt, data, payload)
	}

	// 3. Cancel context and verify clean unregister & memory cleanup.
	cancel()
	_ = resp.Body.Close()

	waitForCondition(t, 2*time.Second, "user unregister after context cancellation", func() bool {
		exists, _ := clientCount(hub, userID)
		return !exists
	})
}

func TestHandler_Stream_HubChannelClosed(t *testing.T) {
	gin.SetMode(gin.TestMode)

	hub := NewHub()
	handler := NewHandler(hub)
	userID := uuid.New()

	w := newSSEResponseWriter()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/notifications/stream", nil)
	c.Set(middleware.CtxUserIDKey, userID)

	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.Stream(c)
	}()

	waitForCondition(t, time.Second, "handler to register client", func() bool {
		exists, _ := clientCount(hub, userID)
		return exists
	})

	ch := getSingleChannel(hub, userID)
	if ch == nil {
		t.Fatal("expected registered channel")
	}
	hub.Unregister(userID, ch)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Handler.Stream did not exit after hub channel was closed")
	}

	if got := w.bodyString(); !strings.Contains(got, "event:connected") {
		t.Fatalf("expected connected event in stream body, got %q", got)
	}
	if got := totalUsers(hub); got != 0 {
		t.Fatalf("expected 0 users in hub, got %d", got)
	}
}

// ======================================================================
// CONSUMER TESTS
// ======================================================================
