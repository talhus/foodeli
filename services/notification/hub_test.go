package notification

import (
	"bytes"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// ======================================================================
// SHARED TEST HELPERS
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
