package notification

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"foodeli/platform/events"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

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

func TestConsumer_HandleMessage(t *testing.T) {
	userID := uuid.New()
	merchantID := uuid.New()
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

	orderWithMerchantPayload, err := json.Marshal(events.OrderCreatedPayload{
		OrderID:         orderID,
		UserID:          userID,
		StoreID:         uuid.New(),
		MerchantID:      merchantID,
		TotalAmount:     2499,
		DeliveryAddress: "123 Main St",
		ItemCount:       2,
		OccurredAt:      occurredAt,
	})
	if err != nil {
		t.Fatalf("marshal order with merchant payload: %v", err)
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
		name              string
		routingKey        string
		body              []byte
		wantEvent         *NotificationEvent
		wantMerchantEvent *NotificationEvent
	}{
		{
			name:              "order.created without merchant_id dispatches to neither customer nor merchant",
			routingKey:        events.OrderCreatedRoutingKey,
			body:              orderPayload,
			wantEvent:         nil,
			wantMerchantEvent: nil,
		},
		{
			name:       "order.created with merchant_id dispatches only to merchant",
			routingKey: events.OrderCreatedRoutingKey,
			body:       orderWithMerchantPayload,
			wantEvent:  nil,
			wantMerchantEvent: &NotificationEvent{
				Type:      "order.created",
				Title:     "New Incoming Order",
				Message:   "New order #12345678 (€24.99, 2 items) arrived in kitchen.",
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
				Title:     "Order Confirmed",
				Message:   "Your order #12345678 has been placed! Payment of €24.99 received.",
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
				Title:     "Order Confirmed",
				Message:   "Your order #12345678 has been placed! Payment of €0.05 received.",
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

	assertEvent := func(t *testing.T, ch <-chan []byte, label string, want *NotificationEvent) {
		t.Helper()
		if want == nil {
			select {
			case unexpected := <-ch:
				t.Fatalf("%s: expected no event, got %q", label, unexpected)
			default:
			}
			return
		}

		select {
		case raw := <-ch:
			var got NotificationEvent
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("%s: failed to unmarshal NotificationEvent: %v (raw: %q)", label, err, raw)
			}
			if got.Type != want.Type {
				t.Errorf("%s: Type = %q, want %q", label, got.Type, want.Type)
			}
			if got.Title != want.Title {
				t.Errorf("%s: Title = %q, want %q", label, got.Title, want.Title)
			}
			if got.Message != want.Message {
				t.Errorf("%s: Message = %q, want %q", label, got.Message, want.Message)
			}
			if got.OrderID != want.OrderID {
				t.Errorf("%s: OrderID = %q, want %q", label, got.OrderID, want.OrderID)
			}
			if !got.CreatedAt.Equal(want.CreatedAt) {
				t.Errorf("%s: CreatedAt = %v, want %v", label, got.CreatedAt, want.CreatedAt)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s: timed out waiting for NotificationEvent", label)
		}
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hub := NewHub()
			userCh := hub.Register(userID)
			merchantCh := hub.Register(merchantID)
			otherCh := hub.Register(otherUserID)
			defer hub.Unregister(userID, userCh)
			defer hub.Unregister(merchantID, merchantCh)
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
			assertEvent(t, otherCh, "other user", nil)
			assertEvent(t, userCh, "customer", tc.wantEvent)
			assertEvent(t, merchantCh, "merchant", tc.wantMerchantEvent)
		})
	}
}

func TestConsumer_CloseNilChannel(t *testing.T) {
	c := &Consumer{}
	c.Close() // must not panic
}

func TestConsumer_OrderCreated_MerchantIDEdgeCases(t *testing.T) {
	userID := uuid.New()
	merchantID := uuid.New()
	orderID := uuid.MustParse("abcdef01-2345-6789-abcd-ef0123456789")
	occurredAt := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)

	tests := []struct {
		name              string
		rawBody           []byte
		sameUserMerchant  bool
		wantCustomerCount int
		wantMerchantCount int
	}{
		{
			name:              "explicit uuid.Nil merchant_id dispatches nothing without panic",
			rawBody:           []byte(fmt.Sprintf(`{"order_id":%q,"user_id":%q,"store_id":%q,"merchant_id":"00000000-0000-0000-0000-000000000000","total_amount":1500,"delivery_address":"Test 1","item_count":1,"occurred_at":%q}`, orderID, userID, uuid.New(), occurredAt.Format(time.RFC3339))),
			wantCustomerCount: 0,
			wantMerchantCount: 0,
		},
		{
			name:              "omitted merchant_id field dispatches nothing without panic",
			rawBody:           []byte(fmt.Sprintf(`{"order_id":%q,"user_id":%q,"store_id":%q,"total_amount":1500,"delivery_address":"Test 1","item_count":1,"occurred_at":%q}`, orderID, userID, uuid.New(), occurredAt.Format(time.RFC3339))),
			wantCustomerCount: 0,
			wantMerchantCount: 0,
		},
		{
			name:              "valid merchant_id with single item delivers only merchant notification",
			rawBody:           []byte(fmt.Sprintf(`{"order_id":%q,"user_id":%q,"store_id":%q,"merchant_id":%q,"total_amount":1450,"delivery_address":"Test 1","item_count":1,"occurred_at":%q}`, orderID, userID, uuid.New(), merchantID, occurredAt.Format(time.RFC3339))),
			wantCustomerCount: 0,
			wantMerchantCount: 1,
		},
		{
			name:              "self-order where user_id equals merchant_id delivers only merchant notification without panic",
			rawBody:           []byte(fmt.Sprintf(`{"order_id":%q,"user_id":%q,"store_id":%q,"merchant_id":%q,"total_amount":990,"delivery_address":"Test 1","item_count":2,"occurred_at":%q}`, orderID, merchantID, uuid.New(), merchantID, occurredAt.Format(time.RFC3339))),
			sameUserMerchant:  true,
			wantMerchantCount: 1,
		},
	}

	drainAll := func(ch <-chan []byte) []NotificationEvent {
		var out []NotificationEvent
		for {
			select {
			case raw := <-ch:
				var evt NotificationEvent
				if err := json.Unmarshal(raw, &evt); err != nil {
					t.Fatalf("failed to unmarshal NotificationEvent %q: %v", raw, err)
				}
				out = append(out, evt)
			default:
				return out
			}
		}
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hub := NewHub()
			custCh := hub.Register(userID)
			merchCh := hub.Register(merchantID)
			defer hub.Unregister(userID, custCh)
			defer hub.Unregister(merchantID, merchCh)

			consumer := &Consumer{hub: hub}
			ack := &stubAcknowledger{}

			consumer.handleMessage(amqp.Delivery{
				Acknowledger: ack,
				DeliveryTag:  99,
				RoutingKey:   events.OrderCreatedRoutingKey,
				Body:         tc.rawBody,
			})

			acks, nacks, rejects := ack.counts()
			if acks != 1 || nacks != 0 || rejects != 0 {
				t.Fatalf("ack counts = (%d,%d,%d), want (1,0,0)", acks, nacks, rejects)
			}

			custEvents := drainAll(custCh)
			merchEvents := drainAll(merchCh)

			if tc.sameUserMerchant {
				if len(custEvents) != 0 {
					t.Fatalf("unrelated customer got %d events, want 0", len(custEvents))
				}
				if len(merchEvents) != tc.wantMerchantCount {
					t.Fatalf("self-order merchant got %d events, want %d", len(merchEvents), tc.wantMerchantCount)
				}
				return
			}

			if len(custEvents) != tc.wantCustomerCount {
				t.Fatalf("customer got %d events, want %d", len(custEvents), tc.wantCustomerCount)
			}
			if len(merchEvents) != tc.wantMerchantCount {
				t.Fatalf("merchant got %d events, want %d", len(merchEvents), tc.wantMerchantCount)
			}

			if tc.wantMerchantCount == 1 {
				got := merchEvents[0]
				if got.Type != "order.created" || got.Title != "New Incoming Order" || got.OrderID != orderID.String() {
					t.Errorf("unexpected merchant event: %+v", got)
				}
			}
		})
	}
}

func TestConsumer_ConcurrentOrderCreatedBurstsToMerchant(t *testing.T) {
	hub := NewHub()
	consumer := &Consumer{hub: hub}
	merchantID := uuid.New()

	// 3 healthy merchant tabs that actively drain notifications
	const numHealthyTabs = 3
	healthyTabs := make([]chan []byte, numHealthyTabs)
	healthyCounts := make([]int, numHealthyTabs)
	var readerWG sync.WaitGroup
	stopReaders := make(chan struct{})

	for i := 0; i < numHealthyTabs; i++ {
		ch := hub.Register(merchantID)
		healthyTabs[i] = ch
		readerWG.Add(1)
		go func(idx int, c <-chan []byte) {
			defer readerWG.Done()
			for {
				select {
				case raw, ok := <-c:
					if !ok {
						return
					}
					var evt NotificationEvent
					if err := json.Unmarshal(raw, &evt); err != nil {
						t.Errorf("healthy tab %d received invalid JSON: %v", idx, err)
						continue
					}
					if evt.Type != "order.created" || evt.Title != "New Incoming Order" {
						t.Errorf("healthy tab %d unexpected event: %+v", idx, evt)
					}
					healthyCounts[idx]++
				case <-stopReaders:
					return
				}
			}
		}(i, ch)
	}

	// 1 slow/stalled merchant tab that NEVER reads (will saturate buffer capacity 16)
	slowTab := hub.Register(merchantID)

	// Burst 60 concurrent order.created messages to the same merchant
	const burstSize = 60
	ack := &stubAcknowledger{}
	var burstWG sync.WaitGroup
	start := make(chan struct{})

	customerIDs := make([]uuid.UUID, burstSize)
	customerChs := make([]chan []byte, burstSize)
	for i := 0; i < burstSize; i++ {
		customerIDs[i] = uuid.New()
		customerChs[i] = hub.Register(customerIDs[i])
	}

	for i := 0; i < burstSize; i++ {
		burstWG.Add(1)
		go func(idx int) {
			defer burstWG.Done()
			<-start

			payload := events.OrderCreatedPayload{
				OrderID:         uuid.New(),
				UserID:          customerIDs[idx],
				StoreID:         uuid.New(),
				MerchantID:      merchantID,
				TotalAmount:     int64((idx + 1) * 100),
				DeliveryAddress: "Mannerheimintie 14, Helsinki",
				ItemCount:       (idx % 4) + 1,
				OccurredAt:      time.Now().UTC(),
			}
			body, err := json.Marshal(payload)
			if err != nil {
				t.Errorf("marshal failed: %v", err)
				return
			}

			consumer.handleMessage(amqp.Delivery{
				Acknowledger: ack,
				DeliveryTag:  uint64(idx + 1),
				RoutingKey:   events.OrderCreatedRoutingKey,
				Body:         body,
			})
		}(i)
	}

	// Concurrently churn ephemeral merchant tabs during the burst
	var churnWG sync.WaitGroup
	for i := 0; i < 10; i++ {
		churnWG.Add(1)
		go func() {
			defer churnWG.Done()
			<-start
			for j := 0; j < 20; j++ {
				tmp := hub.Register(merchantID)
				hub.Unregister(merchantID, tmp)
			}
		}()
	}

	close(start)

	burstDone := make(chan struct{})
	go func() {
		burstWG.Wait()
		churnWG.Wait()
		close(burstDone)
	}()

	select {
	case <-burstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent order.created burst blocked/deadlocked with slow consumer tab")
	}

	// Give healthy reader goroutines a brief window to finish draining buffered messages
	time.Sleep(50 * time.Millisecond)
	close(stopReaders)
	readerWG.Wait()

	acks, nacks, rejects := ack.counts()
	if acks != burstSize || nacks != 0 || rejects != 0 {
		t.Fatalf("ack counts = (ack:%d, nack:%d, reject:%d), want (%d, 0, 0)", acks, nacks, rejects, burstSize)
	}

	// Slow tab must hold exactly 16 valid NotificationEvent payloads (non-blocking drop of excess)
	slowCount := 0
slowDrain:
	for {
		select {
		case raw := <-slowTab:
			var evt NotificationEvent
			if err := json.Unmarshal(raw, &evt); err != nil {
				t.Errorf("slow tab received invalid JSON: %v", err)
			}
			slowCount++
		default:
			break slowDrain
		}
	}
	if slowCount != 16 {
		t.Fatalf("slow tab buffered %d messages, want 16", slowCount)
	}

	// Customers must NOT receive order.created notifications before payment succeeds
	for i := 0; i < burstSize; i++ {
		select {
		case raw := <-customerChs[i]:
			t.Errorf("customer %d unexpectedly received order.created notification: %s", i, string(raw))
		default:
		}
		hub.Unregister(customerIDs[i], customerChs[i])
	}

	// At least some messages must have reached every healthy tab (all 60 unless briefly full)
	for i, cnt := range healthyCounts {
		if cnt == 0 {
			t.Errorf("healthy tab %d received 0 notifications during burst", i)
		}
	}

	// Clean up merchant tabs and confirm zero leaked entries
	for _, ch := range healthyTabs {
		hub.Unregister(merchantID, ch)
	}
	hub.Unregister(merchantID, slowTab)
	if got := totalUsers(hub); got != 0 {
		t.Fatalf("expected 0 users remaining in hub after cleanup, got %d", got)
	}
}
