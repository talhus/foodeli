package notification

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"foodeli/platform/events"
	"foodeli/platform/middleware"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

// ======================================================================
// TEST HELPERS
// ======================================================================

func clientCount(h *Hub, userID uuid.UUID) (bool, int) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	chs, exists := h.clients[userID]
	return exists, len(chs)
}

func totalUsers(h *Hub) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

func getSingleChannel(h *Hub, userID uuid.UUID) chan []byte {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.clients[userID] {
		return ch
	}
	return nil
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

// stubAcknowledger records Ack/Nack/Reject calls made on an amqp.Delivery.
type stubAcknowledger struct {
	mu          sync.Mutex
	ackCalls    int
	nackCalls   int
	rejectCalls int
	lastTag     uint64
	lastMulti   bool
}

func (a *stubAcknowledger) Ack(tag uint64, multiple bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ackCalls++
	a.lastTag = tag
	a.lastMulti = multiple
	return nil
}

func (a *stubAcknowledger) Nack(tag uint64, multiple bool, requeue bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.nackCalls++
	return nil
}

func (a *stubAcknowledger) Reject(tag uint64, requeue bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rejectCalls++
	return nil
}

func (a *stubAcknowledger) counts() (acks, nacks, rejects int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ackCalls, a.nackCalls, a.rejectCalls
}

// sseResponseWriter is a thread-safe http.ResponseWriter implementing
// http.Flusher and http.CloseNotifier for direct Handler.Stream testing.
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

func TestHub_RegisterSendUnregister(t *testing.T) {
	t.Run("single user receives message", func(t *testing.T) {
		hub := NewHub()
		userID := uuid.New()
		ch := hub.Register(userID)

		want := []byte(`{"type":"order.created"}`)
		hub.SendToUser(userID, want)

		select {
		case got := <-ch:
			if !bytes.Equal(got, want) {
				t.Fatalf("got payload %q, want %q", got, want)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for message")
		}

		hub.Unregister(userID, ch)
		if _, open := <-ch; open {
			t.Fatal("expected channel to be closed after Unregister")
		}
	})

	t.Run("multi-tab user receives message on all channels", func(t *testing.T) {
		hub := NewHub()
		userID := uuid.New()
		tabs := []chan []byte{
			hub.Register(userID),
			hub.Register(userID),
			hub.Register(userID),
		}

		want := []byte(`{"event":"multi-tab"}`)
		hub.SendToUser(userID, want)

		for i, ch := range tabs {
			select {
			case got := <-ch:
				if !bytes.Equal(got, want) {
					t.Fatalf("tab %d: got %q, want %q", i, got, want)
				}
			case <-time.After(time.Second):
				t.Fatalf("tab %d: timed out waiting for message", i)
			}
		}

		// Unregister one tab; the remaining two should still receive messages.
		hub.Unregister(userID, tabs[0])
		if _, open := <-tabs[0]; open {
			t.Fatal("tab 0: expected closed channel")
		}

		want2 := []byte(`{"event":"after-close"}`)
		hub.SendToUser(userID, want2)
		for i := 1; i < len(tabs); i++ {
			select {
			case got := <-tabs[i]:
				if !bytes.Equal(got, want2) {
					t.Fatalf("tab %d: got %q, want %q", i, got, want2)
				}
			case <-time.After(time.Second):
				t.Fatalf("tab %d: timed out waiting for second message", i)
			}
		}
	})

	t.Run("isolation between users", func(t *testing.T) {
		hub := NewHub()
		userA := uuid.New()
		userB := uuid.New()
		chA := hub.Register(userA)
		chB := hub.Register(userB)

		want := []byte(`{"for":"userA"}`)
		hub.SendToUser(userA, want)

		select {
		case got := <-chA:
			if !bytes.Equal(got, want) {
				t.Fatalf("userA got %q, want %q", got, want)
			}
		case <-time.After(time.Second):
			t.Fatal("userA timed out waiting for message")
		}

		select {
		case unexpected := <-chB:
			t.Fatalf("userB received unexpected message: %q", unexpected)
		default:
		}
	})

	t.Run("send to unknown user is safe no-op", func(t *testing.T) {
		hub := NewHub()
		hub.SendToUser(uuid.New(), []byte("nobody listening"))
		if got := totalUsers(hub); got != 0 {
			t.Fatalf("expected 0 users in hub, got %d", got)
		}
	})

	t.Run("duplicate and unknown unregister do not panic", func(t *testing.T) {
		hub := NewHub()
		userID := uuid.New()
		ch1 := hub.Register(userID)
		ch2 := hub.Register(userID)

		// Double unregister on ch1.
		hub.Unregister(userID, ch1)
		hub.Unregister(userID, ch1)

		// Unregistering ch2 under a wrong userID should not remove it from userID.
		hub.Unregister(uuid.New(), ch2)
		if exists, cnt := clientCount(hub, userID); !exists || cnt != 1 {
			t.Fatalf("expected userID to still have 1 channel, got exists=%v count=%d", exists, cnt)
		}

		// Unregistering an unrelated channel for userID should not panic or disturb ch2.
		hub.Unregister(userID, make(chan []byte))
		if exists, cnt := clientCount(hub, userID); !exists || cnt != 1 {
			t.Fatalf("expected userID to still have 1 channel, got exists=%v count=%d", exists, cnt)
		}

		// Triple unregister on ch2.
		hub.Unregister(userID, ch2)
		hub.Unregister(userID, ch2)
		hub.Unregister(userID, ch2)
	})
}

func TestHub_MemoryCleanup(t *testing.T) {
	hub := NewHub()
	userA := uuid.New()
	userB := uuid.New()

	chA1 := hub.Register(userA)
	chA2 := hub.Register(userA)
	chB1 := hub.Register(userB)

	if got := totalUsers(hub); got != 2 {
		t.Fatalf("expected 2 users, got %d", got)
	}

	hub.Unregister(userA, chA1)
	if exists, cnt := clientCount(hub, userA); !exists || cnt != 1 {
		t.Fatalf("after removing 1 of 2 tabs: exists=%v count=%d, want true, 1", exists, cnt)
	}

	hub.Unregister(userA, chA2)
	if exists, cnt := clientCount(hub, userA); exists || cnt != 0 {
		t.Fatalf("after removing last tab for userA: exists=%v count=%d, want false, 0", exists, cnt)
	}
	if exists, cnt := clientCount(hub, userB); !exists || cnt != 1 {
		t.Fatalf("userB should remain registered: exists=%v count=%d, want true, 1", exists, cnt)
	}

	hub.Unregister(userB, chB1)
	if exists, cnt := clientCount(hub, userB); exists || cnt != 0 {
		t.Fatalf("after removing last tab for userB: exists=%v count=%d, want false, 0", exists, cnt)
	}
	if got := totalUsers(hub); got != 0 {
		t.Fatalf("expected clients map to be empty, got %d entries", got)
	}
}

func TestHub_SlowConsumerNonBlockingDrop(t *testing.T) {
	hub := NewHub()
	userID := uuid.New()
	slowCh := hub.Register(userID)

	const totalMessages = 50
	const bufCapacity = 16

	// Send >16 messages with no reader; SendToUser must never block.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < totalMessages; i++ {
			hub.SendToUser(userID, []byte(fmt.Sprintf("msg-%d", i)))
		}
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SendToUser blocked on slow consumer channel")
	}

	// Register a healthy second tab while slowCh is still completely full.
	// Sending another message must not block and must still reach healthyCh.
	healthyCh := hub.Register(userID)
	afterFull := []byte("msg-after-full")
	sendDone := make(chan struct{})
	go func() {
		defer close(sendDone)
		hub.SendToUser(userID, afterFull)
	}()

	select {
	case <-sendDone:
	case <-time.After(time.Second):
		t.Fatal("SendToUser blocked when slow tab was full and healthy tab was present")
	}

	select {
	case got := <-healthyCh:
		if !bytes.Equal(got, afterFull) {
			t.Fatalf("healthy tab got %q, want %q", got, afterFull)
		}
	case <-time.After(time.Second):
		t.Fatal("healthy tab did not receive message while slow tab was full")
	}

	// Slow channel must hold exactly bufCapacity (16) earliest messages; the rest were dropped.
	var receivedSlow [][]byte
loop:
	for {
		select {
		case msg := <-slowCh:
			receivedSlow = append(receivedSlow, msg)
		default:
			break loop
		}
	}

	if len(receivedSlow) != bufCapacity {
		t.Fatalf("slow tab buffered %d messages, want %d", len(receivedSlow), bufCapacity)
	}
	for i := 0; i < bufCapacity; i++ {
		want := fmt.Sprintf("msg-%d", i)
		if string(receivedSlow[i]) != want {
			t.Fatalf("slow tab message %d: got %q, want %q", i, receivedSlow[i], want)
		}
	}
}

func TestHub_HighConcurrencyStress(t *testing.T) {
	hub := NewHub()

	const (
		numUsers    = 16
		numClients  = 80
		numSenders  = 40
		clientIters = 40
		senderIters = 100
	)

	users := make([]uuid.UUID, numUsers)
	for i := range users {
		users[i] = uuid.New()
	}

	var wg sync.WaitGroup

	// Clients concurrently register, optionally read, unregister, and double-unregister.
	for i := 0; i < numClients; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			userID := users[id%numUsers]
			for j := 0; j < clientIters; j++ {
				ch := hub.Register(userID)

				// Half of the iterations drain briefly before unregistering.
				if (id+j)%2 == 0 {
					select {
					case <-ch:
					default:
					}
				}

				// Perform concurrent duplicate Unregister calls to verify no double-close panic.
				var unregWG sync.WaitGroup
				for k := 0; k < 2; k++ {
					unregWG.Add(1)
					go func() {
						defer unregWG.Done()
						hub.Unregister(userID, ch)
					}()
				}
				unregWG.Wait()
			}
		}(i)
	}

	// Senders concurrently broadcast to active and random user IDs.
	for i := 0; i < numSenders; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := []byte(fmt.Sprintf(`{"sender":%d}`, id))
			for j := 0; j < senderIters; j++ {
				if j%5 == 0 {
					hub.SendToUser(uuid.New(), payload)
				} else {
					hub.SendToUser(users[(id+j)%numUsers], payload)
				}
			}
		}(i)
	}

	wg.Wait()

	if got := totalUsers(hub); got != 0 {
		t.Fatalf("expected all users cleaned up after stress test, got %d remaining", got)
	}
}

// ======================================================================
// HANDLER TESTS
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

func TestConsumer_HandleMessage(t *testing.T) {
	userID := uuid.New()
	otherUserID := uuid.New()
	orderID := uuid.MustParse("12345678-abcd-ef01-2345-6789abcdef01")
	occurredAt := time.Date(2026, 12, 25, 10, 30, 0, 0, time.UTC)

	orderPayload, err := json.Marshal(events.OrderCreatedPayload{
		OrderID:         orderID,
		UserID:          userID,
		StoreID:         uuid.New(),
		TotalAmount:     2499,
		DeliveryAddress: "123 Main St",
		ItemCount:       2,
		OccurredAt:      occurredAt,
	})
	if err != nil {
		t.Fatalf("marshal order payload: %v", err)
	}

	paymentPayload, err := json.Marshal(events.PaymentSucceededPayload{
		PaymentID:     uuid.New(),
		OrderID:       orderID,
		UserID:        userID,
		Amount:        2499,
		PaymentMethod: "card",
		TransactionID: "tx_123",
		OccurredAt:    occurredAt,
	})
	if err != nil {
		t.Fatalf("marshal payment payload: %v", err)
	}

	smallPaymentPayload, err := json.Marshal(events.PaymentSucceededPayload{
		PaymentID:     uuid.New(),
		OrderID:       orderID,
		UserID:        userID,
		Amount:        5,
		PaymentMethod: "card",
		TransactionID: "tx_small",
		OccurredAt:    occurredAt,
	})
	if err != nil {
		t.Fatalf("marshal small payment payload: %v", err)
	}

	tests := []struct {
		name       string
		routingKey string
		body       []byte
		wantEvent  *NotificationEvent
	}{
		{
			name:       "order.created valid payload",
			routingKey: events.OrderCreatedRoutingKey,
			body:       orderPayload,
			wantEvent: &NotificationEvent{
				Type:      "order.created",
				Title:     "Order Placed",
				Message:   "Your order #12345678 has been placed successfully!",
				OrderID:   orderID.String(),
				CreatedAt: occurredAt,
			},
		},
		{
			name:       "payment.succeeded valid payload",
			routingKey: events.PaymentSucceededRoutingKey,
			body:       paymentPayload,
			wantEvent: &NotificationEvent{
				Type:      "payment.succeeded",
				Title:     "Payment Successful",
				Message:   "Payment of €24.99 received for order #12345678.",
				OrderID:   orderID.String(),
				CreatedAt: occurredAt,
			},
		},
		{
			name:       "payment.succeeded small cent amount",
			routingKey: events.PaymentSucceededRoutingKey,
			body:       smallPaymentPayload,
			wantEvent: &NotificationEvent{
				Type:      "payment.succeeded",
				Title:     "Payment Successful",
				Message:   "Payment of €0.05 received for order #12345678.",
				OrderID:   orderID.String(),
				CreatedAt: occurredAt,
			},
		},
		{
			name:       "order.created invalid JSON",
			routingKey: events.OrderCreatedRoutingKey,
			body:       []byte(`{invalid-json`),
			wantEvent:  nil,
		},
		{
			name:       "payment.succeeded invalid JSON",
			routingKey: events.PaymentSucceededRoutingKey,
			body:       []byte(`not json at all`),
			wantEvent:  nil,
		},
		{
			name:       "unknown routing key",
			routingKey: "order.cancelled",
			body:       orderPayload,
			wantEvent:  nil,
		},
		{
			name:       "empty routing key",
			routingKey: "",
			body:       orderPayload,
			wantEvent:  nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hub := NewHub()
			userCh := hub.Register(userID)
			otherCh := hub.Register(otherUserID)
			defer hub.Unregister(userID, userCh)
			defer hub.Unregister(otherUserID, otherCh)

			consumer := &Consumer{hub: hub}
			ack := &stubAcknowledger{}

			delivery := amqp.Delivery{
				Acknowledger: ack,
				DeliveryTag:  42,
				RoutingKey:   tc.routingKey,
				Body:         tc.body,
			}

			consumer.handleMessage(delivery)

			acks, nacks, rejects := ack.counts()
			if acks != 1 || nacks != 0 || rejects != 0 {
				t.Fatalf("ack counts = (ack:%d, nack:%d, reject:%d), want (1, 0, 0)", acks, nacks, rejects)
			}
			if ack.lastTag != 42 || ack.lastMulti {
				t.Fatalf("ack args = (tag:%d, multiple:%v), want (42, false)", ack.lastTag, ack.lastMulti)
			}

			// Other user must never receive anything.
			select {
			case unexpected := <-otherCh:
				t.Fatalf("other user received unexpected message: %q", unexpected)
			default:
			}

			if tc.wantEvent == nil {
				select {
				case unexpected := <-userCh:
					t.Fatalf("expected no event, got %q", unexpected)
				default:
				}
				return
			}

			select {
			case raw := <-userCh:
				var got NotificationEvent
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatalf("failed to unmarshal NotificationEvent: %v (raw: %q)", err, raw)
				}
				if got.Type != tc.wantEvent.Type {
					t.Errorf("Type = %q, want %q", got.Type, tc.wantEvent.Type)
				}
				if got.Title != tc.wantEvent.Title {
					t.Errorf("Title = %q, want %q", got.Title, tc.wantEvent.Title)
				}
				if got.Message != tc.wantEvent.Message {
					t.Errorf("Message = %q, want %q", got.Message, tc.wantEvent.Message)
				}
				if got.OrderID != tc.wantEvent.OrderID {
					t.Errorf("OrderID = %q, want %q", got.OrderID, tc.wantEvent.OrderID)
				}
				if !got.CreatedAt.Equal(tc.wantEvent.CreatedAt) {
					t.Errorf("CreatedAt = %v, want %v", got.CreatedAt, tc.wantEvent.CreatedAt)
				}
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for NotificationEvent on user channel")
			}
		})
	}
}

func TestConsumer_CloseNilChannel(t *testing.T) {
	c := &Consumer{}
	c.Close() // must not panic
}
