package order_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"foodeli/platform/events"
	"foodeli/platform/middleware"
	"foodeli/services/order"
	"foodeli/services/product"
	"foodeli/services/store"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

type MockStoreChecker struct {
	stores map[uuid.UUID]*store.Store
}

type MockEventPublisher struct {
	lastRoutingKey string
	lastPayload    any
}

func (m *MockEventPublisher) PublishJSON(ctx context.Context, routingKey string, payload any) error {
	m.lastRoutingKey = routingKey
	m.lastPayload = payload
	return nil
}

// get store
func (m *MockStoreChecker) GetStore(ctx context.Context, id uuid.UUID) (*store.Store, error) {
	st, exists := m.stores[id]
	if !exists {
		return nil, order.ErrStoreNotFound
	}
	return st, nil
}

// get merchant store
func (m *MockStoreChecker) GetMerchantStore(ctx context.Context, merchantID uuid.UUID) (*store.Store, error) {
	for _, st := range m.stores {
		if st.MerchantID == merchantID {
			return st, nil
		}
	}
	return nil, order.ErrStoreNotFound
}

//mock product checker

type MockProductChecker struct {
	products map[uuid.UUID]*product.Product
}

// get product by id
func (m *MockProductChecker) GetProductById(ctx context.Context, id uuid.UUID) (*product.Product, error) {
	product, exists := m.products[id]
	if !exists {
		return nil, order.ErrProductNotFound
	}
	return product, nil
}

// list products by store id
func (m *MockProductChecker) ListProductsByStoreId(ctx context.Context, storeId uuid.UUID) ([]product.Product, error) {
	result := make([]product.Product, 0)
	for _, p := range m.products {
		if p.StoreID == storeId && p.DeletedAt == nil {
			result = append(result, *p)
		}
	}
	return result, nil
}

// mock order repo
type MockOrderRepository struct {
	orders map[uuid.UUID]*order.Order
}

func NewMockOrderRepository() *MockOrderRepository {
	return &MockOrderRepository{
		orders: make(map[uuid.UUID]*order.Order),
	}
}

// REPOS
func (m *MockOrderRepository) CreateOrder(ctx context.Context, req *order.Order) (*order.Order, error) {
	if req.IdempotencyKey != "" {
		for _, existing := range m.orders {
			if existing.UserID == req.UserID && existing.IdempotencyKey == req.IdempotencyKey {
				return existing, nil
			}
		}
	}
	m.orders[req.ID] = req
	return req, nil
}

func (m *MockOrderRepository) GetById(ctx context.Context, id uuid.UUID) (*order.Order, error) {
	orders, exists := m.orders[id]
	if !exists {
		return nil, order.ErrOrderNotFound
	}
	return orders, nil
}

func (m *MockOrderRepository) ListByUserID(ctx context.Context, userID uuid.UUID) ([]order.Order, error) {
	var orders []order.Order
	for _, o := range m.orders {
		if o.UserID == userID {
			orders = append(orders, *o)
		}
	}
	return orders, nil
}

func (m *MockOrderRepository) ListByStoreID(ctx context.Context, storeID uuid.UUID) ([]order.Order, error) {
	var orders []order.Order
	for _, o := range m.orders {
		if o.StoreID == storeID {
			orders = append(orders, *o)
		}
	}
	return orders, nil
}

func (m *MockOrderRepository) UpdateStatus(ctx context.Context, id uuid.UUID, status string) error {
	orders, exists := m.orders[id]
	if !exists {
		return order.ErrOrderNotFound
	}
	orders.Status = status
	return nil
}

func generateTestTokenWithEmail(userID uuid.UUID, email, role, secret string) string {
	claims := middleware.JWTClaims{
		UserID: userID,
		Email:  email,
		Role:   role,
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, _ := token.SignedString([]byte(secret))
	return s
}

func generateTestToken(userID uuid.UUID, role string, secret string) string {
	return generateTestTokenWithEmail(userID, "test@example.com", role, secret)
}

func setupOrderRouter() (*gin.Engine, *MockStoreChecker, *MockProductChecker, *MockOrderRepository, *MockEventPublisher, string) {
	gin.SetMode(gin.TestMode)
	r := gin.New()

	mockStore := &MockStoreChecker{stores: make(map[uuid.UUID]*store.Store)}
	mockProduct := &MockProductChecker{products: make(map[uuid.UUID]*product.Product)}
	mockOrderRepo := NewMockOrderRepository()
	mockEvt := &MockEventPublisher{}

	service := order.NewService(mockStore, mockProduct, mockOrderRepo, mockEvt)
	handler := order.NewHandler(service)

	jwtSecret := "order_test_secret"
	v1 := r.Group("/api/v1")
	handler.RegisterRoutes(v1, middleware.AuthMiddleware(jwtSecret))

	return r, mockStore, mockProduct, mockOrderRepo, mockEvt, jwtSecret
}

// ========================
// TESTS
// ========================
func TestOrderCreationAndIdempotency(t *testing.T) {
	r, mockStore, mockProduct, mockOrderRepo, mockEvt, secret := setupOrderRouter()

	merchantID := uuid.New()
	customerID := uuid.New()
	storeID := uuid.New()
	productID := uuid.New()

	// Seed store and product into mocks
	mockStore.stores[storeID] = &store.Store{
		ID:         storeID,
		MerchantID: merchantID,
		Name:       "Pizza Hub",
		Address:    "Moda Cad. No:42 Istanbul",
	}

	mockProduct.products[productID] = &product.Product{
		ID:      productID,
		StoreID: storeID,
		Name:    "Margherita Pizza",
		Price:   1500, // 15.00 TL in cents
		Stock:   10,
	}

	customerToken := generateTestToken(customerID, "customer", secret)

	orderPayload := order.CreateOrderRequest{
		StoreID:         storeID,
		DeliveryAddress: "Kadikoy Moda Cad. No:10 Istanbul",
		Items: []order.OrderItemRequest{
			{
				ProductID: productID,
				Quantity:  2,
			},
		},
	}
	body, _ := json.Marshal(orderPayload)

	// 1. First Checkout Request with Idempotency-Key
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/orders", bytes.NewBuffer(body))
	req1.Header.Set("Authorization", "Bearer "+customerToken)
	req1.Header.Set("Content-Type", "application/json")
	req1.Header.Set("Idempotency-Key", "idemp-key-001")
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, req1)

	if w1.Code != http.StatusCreated {
		t.Fatalf("expected status 201 Created on first checkout, got %d. Body: %s", w1.Code, w1.Body.String())
	}

	var resp1 struct {
		Data order.Order `json:"data"`
	}
	if err := json.Unmarshal(w1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("failed to parse order response: %v", err)
	}

	firstOrder := resp1.Data
	if firstOrder.TotalAmount != 3000 { // 2 * 1500
		t.Errorf("expected total_amount 3000, got %d", firstOrder.TotalAmount)
	}
	if firstOrder.Status != order.StatusPending {
		t.Errorf("expected status %s, got %s", order.StatusPending, firstOrder.Status)
	}
	if len(firstOrder.Items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(firstOrder.Items))
	}
	if firstOrder.Items[0].ProductName != "Margherita Pizza" {
		t.Errorf("expected product_name 'Margherita Pizza', got %s", firstOrder.Items[0].ProductName)
	}
	if firstOrder.Items[0].UnitPrice != 1500 {
		t.Errorf("expected unit_price 1500, got %d", firstOrder.Items[0].UnitPrice)
	}
	if firstOrder.Items[0].Subtotal != 3000 {
		t.Errorf("expected subtotal 3000, got %d", firstOrder.Items[0].Subtotal)
	}

	// 2. Second Checkout Request with the EXACT SAME Idempotency-Key (Duplicate submission)
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/orders", bytes.NewBuffer(body))
	req2.Header.Set("Authorization", "Bearer "+customerToken)
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Idempotency-Key", "idemp-key-001")
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req2)

	if w2.Code != http.StatusCreated {
		t.Fatalf("expected status 201 on idempotent checkout, got %d. Body: %s", w2.Code, w2.Body.String())
	}

	var resp2 struct {
		Data order.Order `json:"data"`
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("failed to parse second order response: %v", err)
	}

	secondOrder := resp2.Data
	if secondOrder.ID != firstOrder.ID {
		t.Errorf("expected idempotent response to return identical order ID %s, got %s", firstOrder.ID, secondOrder.ID)
	}

	// 3. Verify that only 1 order exists in the repository
	if len(mockOrderRepo.orders) != 1 {
		t.Errorf("expected exactly 1 order in storage due to idempotency, got %d", len(mockOrderRepo.orders))
	}

	// 4. Verify MerchantID was propagated for outbox enqueueing and direct event publishing
	savedOrder, ok := mockOrderRepo.orders[firstOrder.ID]
	if !ok {
		t.Fatalf("expected order %s in mock repository", firstOrder.ID)
	}
	if savedOrder.MerchantID != merchantID {
		t.Errorf("expected saved order transient MerchantID %s, got %s", merchantID, savedOrder.MerchantID)
	}
	if mockEvt.lastRoutingKey != events.OrderCreatedRoutingKey {
		t.Errorf("expected routing key %q, got %q", events.OrderCreatedRoutingKey, mockEvt.lastRoutingKey)
	}
	evtPayload, ok := mockEvt.lastPayload.(*events.OrderCreatedPayload)
	if !ok {
		t.Fatalf("expected *events.OrderCreatedPayload, got %T", mockEvt.lastPayload)
	}
	if evtPayload.MerchantID != merchantID {
		t.Errorf("expected event payload MerchantID %s, got %s", merchantID, evtPayload.MerchantID)
	}
}

func TestOrderValidationAndStockErrors(t *testing.T) {
	r, mockStore, mockProduct, _, _, secret := setupOrderRouter()
	merchantID := uuid.New()
	customerID := uuid.New()
	storeID := uuid.New()
	productID := uuid.New()

	// Mock Store
	mockStore.stores[storeID] = &store.Store{
		ID:         storeID,
		MerchantID: merchantID,
		Name:       "Burger Hub",
		Address:    "Tampere",
	}

	// Mock Product with only 3 in stock
	mockProduct.products[productID] = &product.Product{
		ID:      productID,
		StoreID: storeID,
		Name:    "CheeseBurger",
		Price:   2500,
		Stock:   3,
	}

	customerToken := generateTestToken(customerID, "customer", secret)

	tests := []struct {
		name           string
		storeID        uuid.UUID
		items          []order.OrderItemRequest
		expectedStatus int
	}{
		{
			name:           "EmptyItems",
			storeID:        storeID,
			items:          []order.OrderItemRequest{},
			expectedStatus: http.StatusBadRequest,
		},
		{
			name:           "NonExistentStore",
			storeID:        uuid.New(),
			items:          []order.OrderItemRequest{{ProductID: productID, Quantity: 1}},
			expectedStatus: http.StatusNotFound,
		},
		{
			name:           "NonExistentProduct",
			storeID:        storeID,
			items:          []order.OrderItemRequest{{ProductID: uuid.New(), Quantity: 1}},
			expectedStatus: http.StatusNotFound,
		},
		{
			name:           "InsufficientStock",
			storeID:        storeID,
			items:          []order.OrderItemRequest{{ProductID: productID, Quantity: 10}}, // Stock is only 3!
			expectedStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := order.CreateOrderRequest{
				StoreID:         tc.storeID,
				DeliveryAddress: "Lielahti 40, Tampere",
				Items:           tc.items,
			}
			body, _ := json.Marshal(payload)

			req := httptest.NewRequest(http.MethodPost, "/api/v1/orders", bytes.NewBuffer(body))
			req.Header.Set("Authorization", "Bearer "+customerToken)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != tc.expectedStatus {
				t.Errorf("expected status %d, got %d. Body: %s", tc.expectedStatus, w.Code, w.Body.String())
			}
		})
	}
}

func TestOrderStatusTransitionsAndPermissions(t *testing.T) {
	r, mockStore, _, mockOrderRepo, _, secret := setupOrderRouter()

	merchantAID := uuid.New()
	merchantBID := uuid.New()
	customerAID := uuid.New()
	customerBID := uuid.New()
	storeAID := uuid.New()
	storeBID := uuid.New()
	orderID := uuid.New()

	// Seed Stores
	mockStore.stores[storeAID] = &store.Store{ID: storeAID, MerchantID: merchantAID, Name: "Store A"}
	mockStore.stores[storeBID] = &store.Store{ID: storeBID, MerchantID: merchantBID, Name: "Store B"}

	// Seed Initial Order in Store A with status PENDING
	mockOrderRepo.orders[orderID] = &order.Order{
		ID:              orderID,
		UserID:          customerAID,
		StoreID:         storeAID,
		DeliveryAddress: "Customer A Address",
		TotalAmount:     5000,
		Status:          order.StatusPending,
	}

	merchantAToken := generateTestToken(merchantAID, "merchant", secret)
	merchantBToken := generateTestToken(merchantBID, "merchant", secret)
	customerBToken := generateTestToken(customerBID, "customer", secret)

	// 1. Customer B tries to view Customer A's order -> Should be 403 Forbidden
	t.Run("CustomerCannotViewOthersOrder", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/orders/"+orderID.String(), nil)
		req.Header.Set("Authorization", "Bearer "+customerBToken)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusForbidden {
			t.Errorf("expected 403 Forbidden, got %d", w.Code)
		}
	})

	// 2. Merchant B (owner of Store B) tries to update Store A's order -> Should be 403 Forbidden
	t.Run("MerchantCannotUpdateOthersStoreOrder", func(t *testing.T) {
		body, _ := json.Marshal(map[string]string{"status": order.StatusConfirmed})
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/orders/"+orderID.String()+"/status", bytes.NewBuffer(body))
		req.Header.Set("Authorization", "Bearer "+merchantBToken)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusForbidden {
			t.Errorf("expected 403 Forbidden, got %d", w.Code)
		}
	})

	// 3. Valid Lifecycle Transitions by Merchant A: PENDING -> CONFIRMED -> PREPARING -> DELIVERED
	transitions := []string{order.StatusConfirmed, order.StatusPreparing, order.StatusDelivered}
	for _, nextStatus := range transitions {
		t.Run("TransitionTo_"+nextStatus, func(t *testing.T) {
			body, _ := json.Marshal(map[string]string{"status": nextStatus})
			req := httptest.NewRequest(http.MethodPatch, "/api/v1/orders/"+orderID.String()+"/status", bytes.NewBuffer(body))
			req.Header.Set("Authorization", "Bearer "+merchantAToken)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("expected 200 OK for transition to %s, got %d. Body: %s", nextStatus, w.Code, w.Body.String())
			}
		})
	}

	// 4. Invalid Transition: Order is already DELIVERED, attempting to transition back to PREPARING -> 400 Bad Request
	t.Run("InvalidTransitionFromDelivered", func(t *testing.T) {
		body, _ := json.Marshal(map[string]string{"status": order.StatusPreparing})
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/orders/"+orderID.String()+"/status", bytes.NewBuffer(body))
		req.Header.Set("Authorization", "Bearer "+merchantAToken)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusBadRequest {
			t.Errorf("expected 400 Bad Request for invalid transition from DELIVERED, got %d", w.Code)
		}
	})
}

func TestListOrders(t *testing.T) {
	r, mockStore, _, mockOrderRepo, _, secret := setupOrderRouter()

	merchantID := uuid.New()
	customerID := uuid.New()
	storeID := uuid.New()

	mockStore.stores[storeID] = &store.Store{ID: storeID, MerchantID: merchantID, Name: "Store X"}

	order1 := &order.Order{
		ID:          uuid.New(),
		UserID:      customerID,
		StoreID:     storeID,
		TotalAmount: 1000,
		Status:      order.StatusPending,
	}
	mockOrderRepo.orders[order1.ID] = order1

	customerToken := generateTestToken(customerID, "customer", secret)
	merchantToken := generateTestToken(merchantID, "merchant", secret)

	// 1. List Customer Orders
	t.Run("ListCustomerOrders", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/orders/customer/mine", nil)
		req.Header.Set("Authorization", "Bearer "+customerToken)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", w.Code)
		}

		var resp struct {
			Data []order.Order `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to parse response: %v", err)
		}
		if len(resp.Data) != 1 {
			t.Errorf("expected 1 order, got %d", len(resp.Data))
		}
	})

	// 2. List Merchant Orders
	t.Run("ListMerchantOrders", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/orders/merchant/mine", nil)
		req.Header.Set("Authorization", "Bearer "+merchantToken)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", w.Code)
		}

		var resp struct {
			Data []order.Order `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to parse response: %v", err)
		}
		if len(resp.Data) != 1 {
			t.Errorf("expected 1 order, got %d", len(resp.Data))
		}
	})
}

func TestSimulateDemoOrder(t *testing.T) {
	t.Run("demo merchant simulates order with up to 2 in-stock products", func(t *testing.T) {
		r, mockStore, mockProduct, mockOrderRepo, mockEvt, secret := setupOrderRouter()

		demoMerchantID := uuid.New()
		storeID := uuid.New()
		mockStore.stores[storeID] = &store.Store{
			ID:         storeID,
			MerchantID: demoMerchantID,
			Name:       "Nordic Bistro",
			Address:    "Kamppi, Helsinki",
		}

		outOfStockID := uuid.New()
		inStock1ID := uuid.New()
		inStock2ID := uuid.New()
		inStock3ID := uuid.New()
		mockProduct.products[outOfStockID] = &product.Product{ID: outOfStockID, StoreID: storeID, Name: "Sold Out", Price: 1200, Stock: 0}
		mockProduct.products[inStock1ID] = &product.Product{ID: inStock1ID, StoreID: storeID, Name: "Salmon Soup", Price: 1450, Stock: 5}
		mockProduct.products[inStock2ID] = &product.Product{ID: inStock2ID, StoreID: storeID, Name: "Rye Burger", Price: 1690, Stock: 4}
		mockProduct.products[inStock3ID] = &product.Product{ID: inStock3ID, StoreID: storeID, Name: "Meatballs", Price: 1590, Stock: 3}

		token := generateTestTokenWithEmail(demoMerchantID, order.DemoMerchantEmail, "merchant", secret)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/orders/demo/simulate", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusCreated {
			t.Fatalf("expected 201 Created, got %d. Body: %s", w.Code, w.Body.String())
		}

		var resp struct {
			Data order.Order `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to parse response: %v", err)
		}

		created := resp.Data
		if created.UserID.String() != order.DemoCustomerID {
			t.Errorf("expected demo customer ID %s, got %s", order.DemoCustomerID, created.UserID)
		}
		if created.StoreID != storeID {
			t.Errorf("expected store ID %s, got %s", storeID, created.StoreID)
		}
		if len(created.Items) != 2 {
			t.Fatalf("expected 2 items, got %d", len(created.Items))
		}
		for _, item := range created.Items {
			if item.ProductID == outOfStockID {
				t.Errorf("expected out-of-stock product to be excluded")
			}
			if item.Quantity != 1 {
				t.Errorf("expected quantity 1, got %d", item.Quantity)
			}
		}

		saved := mockOrderRepo.orders[created.ID]
		if saved == nil || saved.MerchantID != demoMerchantID {
			t.Errorf("expected saved order MerchantID %s", demoMerchantID)
		}
		evtPayload, ok := mockEvt.lastPayload.(*events.OrderCreatedPayload)
		if !ok || evtPayload.MerchantID != demoMerchantID {
			t.Errorf("expected OrderCreatedPayload with MerchantID %s, got %#v", demoMerchantID, mockEvt.lastPayload)
		}
	})

	t.Run("demo merchant with single in-stock product creates 1-item order", func(t *testing.T) {
		r, mockStore, mockProduct, _, _, secret := setupOrderRouter()

		demoMerchantID := uuid.New()
		storeID := uuid.New()
		mockStore.stores[storeID] = &store.Store{ID: storeID, MerchantID: demoMerchantID, Name: "Mini Cafe"}
		prodID := uuid.New()
		mockProduct.products[prodID] = &product.Product{ID: prodID, StoreID: storeID, Name: "Karelian Pie", Price: 650, Stock: 2}

		token := generateTestTokenWithEmail(demoMerchantID, order.DemoMerchantEmail, "merchant", secret)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/orders/demo/simulate", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusCreated {
			t.Fatalf("expected 201 Created, got %d. Body: %s", w.Code, w.Body.String())
		}
		var resp struct {
			Data order.Order `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to parse response: %v", err)
		}
		if len(resp.Data.Items) != 1 || resp.Data.Items[0].ProductID != prodID {
			t.Errorf("expected 1 item (%s), got %+v", prodID, resp.Data.Items)
		}
	})

	t.Run("other merchant account is forbidden", func(t *testing.T) {
		r, mockStore, mockProduct, mockOrderRepo, _, secret := setupOrderRouter()

		otherMerchantID := uuid.New()
		storeID := uuid.New()
		mockStore.stores[storeID] = &store.Store{ID: storeID, MerchantID: otherMerchantID, Name: "Other Store"}
		prodID := uuid.New()
		mockProduct.products[prodID] = &product.Product{ID: prodID, StoreID: storeID, Name: "Dish", Price: 1000, Stock: 5}

		token := generateTestTokenWithEmail(otherMerchantID, "other-merchant@example.com", "merchant", secret)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/orders/demo/simulate", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 Forbidden, got %d. Body: %s", w.Code, w.Body.String())
		}
		if len(mockOrderRepo.orders) != 0 {
			t.Errorf("expected no orders created, got %d", len(mockOrderRepo.orders))
		}
	})

	t.Run("customer role is forbidden", func(t *testing.T) {
		r, _, _, mockOrderRepo, _, secret := setupOrderRouter()

		token := generateTestTokenWithEmail(uuid.New(), order.DemoMerchantEmail, "customer", secret)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/orders/demo/simulate", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 Forbidden, got %d. Body: %s", w.Code, w.Body.String())
		}
		if len(mockOrderRepo.orders) != 0 {
			t.Errorf("expected no orders created, got %d", len(mockOrderRepo.orders))
		}
	})

	t.Run("all out of stock returns 400", func(t *testing.T) {
		r, mockStore, mockProduct, _, _, secret := setupOrderRouter()

		demoMerchantID := uuid.New()
		storeID := uuid.New()
		mockStore.stores[storeID] = &store.Store{ID: storeID, MerchantID: demoMerchantID, Name: "Empty Store"}
		prodID := uuid.New()
		mockProduct.products[prodID] = &product.Product{ID: prodID, StoreID: storeID, Name: "Empty", Price: 1000, Stock: 0}

		token := generateTestTokenWithEmail(demoMerchantID, order.DemoMerchantEmail, "merchant", secret)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/orders/demo/simulate", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request, got %d. Body: %s", w.Code, w.Body.String())
		}
	})

	t.Run("merchant without store returns 404", func(t *testing.T) {
		r, _, _, _, _, secret := setupOrderRouter()

		token := generateTestTokenWithEmail(uuid.New(), order.DemoMerchantEmail, "merchant", secret)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/orders/demo/simulate", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusNotFound {
			t.Fatalf("expected 404 Not Found, got %d. Body: %s", w.Code, w.Body.String())
		}
	})
}

// ======================================================================
// THREAD-SAFE ATOMIC MOCKS FOR ADVERSARIAL & CONCURRENCY TESTING
// ======================================================================

type atomicStoreChecker struct {
	mu     sync.RWMutex
	stores map[uuid.UUID]*store.Store
}

func (m *atomicStoreChecker) GetStore(ctx context.Context, id uuid.UUID) (*store.Store, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	st, ok := m.stores[id]
	if !ok {
		return nil, order.ErrStoreNotFound
	}
	cp := *st
	return &cp, nil
}

func (m *atomicStoreChecker) GetMerchantStore(ctx context.Context, merchantID uuid.UUID) (*store.Store, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, st := range m.stores {
		if st.MerchantID == merchantID {
			cp := *st
			return &cp, nil
		}
	}
	return nil, store.ErrStoreNotFound
}

type atomicProductStore struct {
	mu       sync.Mutex
	products map[uuid.UUID]*product.Product
}

func (m *atomicProductStore) GetProductById(ctx context.Context, id uuid.UUID) (*product.Product, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.products[id]
	if !ok || p.DeletedAt != nil {
		return nil, order.ErrProductNotFound
	}
	cp := *p
	return &cp, nil
}

func (m *atomicProductStore) ListProductsByStoreId(ctx context.Context, storeID uuid.UUID) ([]product.Product, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]product.Product, 0)
	for _, p := range m.products {
		if p.StoreID == storeID && p.DeletedAt == nil {
			out = append(out, *p)
		}
	}
	return out, nil
}

func (m *atomicProductStore) stockOf(id uuid.UUID) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.products[id].Stock
}

// atomicOrderRepo simulates PostgreSQL transactional stock deduction + outbox enqueue atomically.
type atomicOrderRepo struct {
	mu           sync.Mutex
	productStore *atomicProductStore
	orders       map[uuid.UUID]*order.Order
	outboxEvents []events.OrderCreatedPayload
}

func (m *atomicOrderRepo) CreateOrder(ctx context.Context, req *order.Order) (*order.Order, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if req.IdempotencyKey != "" {
		for _, existing := range m.orders {
			if existing.UserID == req.UserID && existing.IdempotencyKey == req.IdempotencyKey {
				cp := *existing
				return &cp, nil
			}
		}
	}

	// Lock product store to simulate transactional row-level stock deduction with rollback on failure.
	m.productStore.mu.Lock()
	defer m.productStore.mu.Unlock()

	for _, item := range req.Items {
		p, ok := m.productStore.products[item.ProductID]
		if !ok || p.DeletedAt != nil || p.Stock < item.Quantity {
			return nil, order.ErrInsufficientStock
		}
	}
	for _, item := range req.Items {
		m.productStore.products[item.ProductID].Stock -= item.Quantity
	}

	now := time.Now().UTC()
	cp := *req
	cp.CreatedAt = now
	cp.UpdatedAt = now
	cp.Items = append([]order.OrderItem(nil), req.Items...)
	m.orders[cp.ID] = &cp

	m.outboxEvents = append(m.outboxEvents, events.OrderCreatedPayload{
		OrderID:         cp.ID,
		UserID:          cp.UserID,
		StoreID:         cp.StoreID,
		MerchantID:      cp.MerchantID,
		TotalAmount:     cp.TotalAmount,
		DeliveryAddress: cp.DeliveryAddress,
		ItemCount:       len(cp.Items),
		OccurredAt:      cp.CreatedAt,
	})

	ret := cp
	return &ret, nil
}

func (m *atomicOrderRepo) GetById(ctx context.Context, id uuid.UUID) (*order.Order, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.orders[id]
	if !ok {
		return nil, order.ErrOrderNotFound
	}
	cp := *o
	return &cp, nil
}

func (m *atomicOrderRepo) ListByUserID(ctx context.Context, userID uuid.UUID) ([]order.Order, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []order.Order
	for _, o := range m.orders {
		if o.UserID == userID {
			out = append(out, *o)
		}
	}
	return out, nil
}

func (m *atomicOrderRepo) ListByStoreID(ctx context.Context, storeID uuid.UUID) ([]order.Order, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []order.Order
	for _, o := range m.orders {
		if o.StoreID == storeID {
			out = append(out, *o)
		}
	}
	return out, nil
}

func (m *atomicOrderRepo) UpdateStatus(ctx context.Context, id uuid.UUID, status string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.orders[id]
	if !ok {
		return order.ErrOrderNotFound
	}
	o.Status = status
	return nil
}

type atomicEventPublisher struct {
	mu      sync.Mutex
	routing []string
	events  []events.OrderCreatedPayload
}

func (m *atomicEventPublisher) PublishJSON(ctx context.Context, routingKey string, payload any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.routing = append(m.routing, routingKey)
	if p, ok := payload.(*events.OrderCreatedPayload); ok {
		m.events = append(m.events, *p)
	}
	return nil
}

func setupAtomicOrderRouter() (*gin.Engine, *atomicStoreChecker, *atomicProductStore, *atomicOrderRepo, *atomicEventPublisher, string) {
	gin.SetMode(gin.TestMode)
	r := gin.New()

	st := &atomicStoreChecker{stores: make(map[uuid.UUID]*store.Store)}
	ps := &atomicProductStore{products: make(map[uuid.UUID]*product.Product)}
	repo := &atomicOrderRepo{productStore: ps, orders: make(map[uuid.UUID]*order.Order)}
	evt := &atomicEventPublisher{}

	svc := order.NewService(st, ps, repo, evt)
	h := order.NewHandler(svc)

	secret := "order_adversarial_secret"
	v1 := r.Group("/api/v1")
	h.RegisterRoutes(v1, middleware.AuthMiddleware(secret))

	return r, st, ps, repo, evt, secret
}

func TestSimulateDemoOrder_AdversarialSecurity(t *testing.T) {
	r, st, ps, repo, evt, secret := setupAtomicOrderRouter()

	demoMerchantID := uuid.New()
	storeID := uuid.New()
	prodID := uuid.New()
	st.stores[storeID] = &store.Store{ID: storeID, MerchantID: demoMerchantID, Name: "Demo Kitchen"}
	ps.products[prodID] = &product.Product{ID: prodID, StoreID: storeID, Name: "Salmon Soup", Price: 1450, Stock: 10}

	// 1. Unauthenticated requests -> 401 Unauthorized
	unauthCases := []struct {
		name   string
		header string
	}{
		{"missing authorization header", ""},
		{"malformed authorization header", "Basic abc123"},
		{"invalid bearer token", "Bearer invalid.jwt.token"},
		{"wrong secret token", "Bearer " + generateTestTokenWithEmail(demoMerchantID, order.DemoMerchantEmail, "merchant", "wrong_secret")},
	}
	for _, tc := range unauthCases {
		t.Run("unauth/"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/orders/demo/simulate", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401. Body: %s", w.Code, w.Body.String())
			}
		})
	}

	// 2. Forbidden roles & email spoofing/case/whitespace edge cases -> 403 Forbidden
	forbiddenCases := []struct {
		name  string
		role  string
		email string
	}{
		{"customer role with demo email", "customer", order.DemoMerchantEmail},
		{"customer role with customer email", "customer", "customer@foodeli.fi"},
		{"admin role with demo email", "admin", order.DemoMerchantEmail},
		{"admin role with admin email", "admin", "admin@foodeli.fi"},
		{"unknown role with demo email", "superadmin", order.DemoMerchantEmail},
		{"other merchant email", "merchant", "other@foodeli.fi"},
		{"uppercase demo email", "merchant", "MERCHANT@FOODELI.FI"},
		{"mixed-case demo email", "merchant", "Merchant@foodeli.fi"},
		{"leading whitespace demo email", "merchant", " merchant@foodeli.fi"},
		{"trailing whitespace demo email", "merchant", "merchant@foodeli.fi "},
		{"empty email claim", "merchant", ""},
		{"suffix spoof email", "merchant", "merchant@foodeli.fi.evil.com"},
		{"prefix spoof email", "merchant", "not-merchant@foodeli.fi"},
	}
	for _, tc := range forbiddenCases {
		t.Run("forbidden/"+tc.name, func(t *testing.T) {
			tok := generateTestTokenWithEmail(demoMerchantID, tc.email, tc.role, secret)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/orders/demo/simulate", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403. Body: %s", w.Code, w.Body.String())
			}
		})
	}

	// 3. Direct handler invocation with missing or non-string email context -> 403 Forbidden
	t.Run("handler context email missing or wrong type", func(t *testing.T) {
		svc := order.NewService(st, ps, repo, evt)
		h := order.NewHandler(svc)

		for _, tc := range []struct {
			name string
			set  func(c *gin.Context)
		}{
			{"missing email", func(c *gin.Context) {}},
			{"non-string email", func(c *gin.Context) { c.Set(middleware.CtxUserEmail, 12345) }},
		} {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/orders/demo/simulate", nil)
			c.Set(middleware.CtxUserIDKey, demoMerchantID)
			c.Set(middleware.CtxUserRoleKey, "merchant")
			tc.set(c)
			h.SimulateDemoOrder(c)
			if w.Code != http.StatusForbidden {
				t.Errorf("%s: status = %d, want 403", tc.name, w.Code)
			}
		}
	})

	// 4. Direct service-level guard rejects spoofed emails
	t.Run("service guard rejects non-demo emails", func(t *testing.T) {
		svc := order.NewService(st, ps, repo, evt)
		for _, badEmail := range []string{"other@foodeli.fi", "MERCHANT@FOODELI.FI", " merchant@foodeli.fi ", ""} {
			if _, err := svc.SimulateDemoOrder(context.Background(), demoMerchantID, badEmail); !errors.Is(err, order.ErrDemoSimulationForbidden) {
				t.Errorf("email %q: err = %v, want ErrDemoSimulationForbidden", badEmail, err)
			}
		}
	})

	// Verify zero side effects occurred during all unauthorized/forbidden attempts
	if len(repo.orders) != 0 {
		t.Fatalf("expected 0 orders created during security tests, got %d", len(repo.orders))
	}
	if len(repo.outboxEvents) != 0 {
		t.Fatalf("expected 0 outbox events during security tests, got %d", len(repo.outboxEvents))
	}
	if got := ps.stockOf(prodID); got != 10 {
		t.Fatalf("expected stock untouched (10), got %d", got)
	}
}

func TestSimulateDemoOrder_EdgeCasesAndStockDeduction(t *testing.T) {
	t.Run("valid demo merchant deducts stock, hides merchant_id from JSON, emits outbox event", func(t *testing.T) {
		r, st, ps, repo, evt, secret := setupAtomicOrderRouter()
		demoMerchantID := uuid.New()
		storeID := uuid.New()
		p1 := uuid.New()
		p2 := uuid.New()
		st.stores[storeID] = &store.Store{ID: storeID, MerchantID: demoMerchantID, Name: "Nordic Bistro"}
		ps.products[p1] = &product.Product{ID: p1, StoreID: storeID, Name: "Dish 1", Price: 1200, Stock: 5}
		ps.products[p2] = &product.Product{ID: p2, StoreID: storeID, Name: "Dish 2", Price: 800, Stock: 3}

		tok := generateTestTokenWithEmail(demoMerchantID, order.DemoMerchantEmail, "merchant", secret)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/orders/demo/simulate", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201. Body: %s", w.Code, w.Body.String())
		}

		// MerchantID must NOT be exposed in HTTP JSON response (json:"-")
		var rawResp struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &rawResp); err != nil {
			t.Fatalf("unmarshal raw response: %v", err)
		}
		if _, leaked := rawResp.Data["merchant_id"]; leaked {
			t.Errorf("expected merchant_id to be omitted from order API JSON response, got %v", rawResp.Data["merchant_id"])
		}

		if got1, got2 := ps.stockOf(p1), ps.stockOf(p2); got1 != 4 || got2 != 2 {
			t.Errorf("expected stocks (4, 2) after deduction, got (%d, %d)", got1, got2)
		}
		if len(repo.orders) != 1 {
			t.Fatalf("expected 1 persisted order, got %d", len(repo.orders))
		}
		if len(repo.outboxEvents) != 1 || repo.outboxEvents[0].MerchantID != demoMerchantID {
			t.Fatalf("expected 1 outbox event with MerchantID %s, got %+v", demoMerchantID, repo.outboxEvents)
		}
		if len(evt.events) != 1 || evt.events[0].MerchantID != demoMerchantID {
			t.Fatalf("expected 1 published event with MerchantID %s, got %+v", demoMerchantID, evt.events)
		}
	})

	t.Run("store with zero products returns 400 cleanly", func(t *testing.T) {
		r, st, _, repo, _, secret := setupAtomicOrderRouter()
		demoMerchantID := uuid.New()
		storeID := uuid.New()
		st.stores[storeID] = &store.Store{ID: storeID, MerchantID: demoMerchantID, Name: "Empty Menu"}

		tok := generateTestTokenWithEmail(demoMerchantID, order.DemoMerchantEmail, "merchant", secret)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/orders/demo/simulate", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400. Body: %s", w.Code, w.Body.String())
		}
		if len(repo.orders) != 0 {
			t.Errorf("expected 0 orders, got %d", len(repo.orders))
		}
	})

	t.Run("only soft-deleted in-stock products returns 400 cleanly", func(t *testing.T) {
		r, st, ps, repo, _, secret := setupAtomicOrderRouter()
		demoMerchantID := uuid.New()
		storeID := uuid.New()
		deletedAt := time.Now().UTC()
		st.stores[storeID] = &store.Store{ID: storeID, MerchantID: demoMerchantID, Name: "Deleted Menu"}
		delID := uuid.New()
		ps.products[delID] = &product.Product{ID: delID, StoreID: storeID, Name: "Old Dish", Price: 1000, Stock: 99, DeletedAt: &deletedAt}

		tok := generateTestTokenWithEmail(demoMerchantID, order.DemoMerchantEmail, "merchant", secret)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/orders/demo/simulate", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400. Body: %s", w.Code, w.Body.String())
		}
		if len(repo.orders) != 0 {
			t.Errorf("expected 0 orders, got %d", len(repo.orders))
		}
	})
}

func TestSimulateDemoOrder_ConcurrencyStress(t *testing.T) {
	const concurrency = 20

	runBurst := func(t *testing.T, stockA, stockB int) (created, badReq, other int, finalA, finalB, ordersCount, outboxCount int) {
		t.Helper()
		r, st, ps, repo, _, secret := setupAtomicOrderRouter()
		demoMerchantID := uuid.New()
		storeID := uuid.New()
		pA := uuid.New()
		pB := uuid.New()

		st.stores[storeID] = &store.Store{ID: storeID, MerchantID: demoMerchantID, Name: "Stress Bistro"}
		ps.products[pA] = &product.Product{ID: pA, StoreID: storeID, Name: "Dish A", Price: 1500, Stock: stockA}
		ps.products[pB] = &product.Product{ID: pB, StoreID: storeID, Name: "Dish B", Price: 1200, Stock: stockB}

		tok := generateTestTokenWithEmail(demoMerchantID, order.DemoMerchantEmail, "merchant", secret)

		start := make(chan struct{})
		codes := make([]int, concurrency)
		var wg sync.WaitGroup

		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				req := httptest.NewRequest(http.MethodPost, "/api/v1/orders/demo/simulate", nil)
				req.Header.Set("Authorization", "Bearer "+tok)
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				codes[idx] = w.Code
			}(i)
		}

		close(start)
		wg.Wait()

		for _, code := range codes {
			switch code {
			case http.StatusCreated:
				created++
			case http.StatusBadRequest:
				badReq++
			default:
				other++
				t.Errorf("unexpected HTTP status during concurrent simulate: %d", code)
			}
		}

		finalA = ps.stockOf(pA)
		finalB = ps.stockOf(pB)
		repo.mu.Lock()
		ordersCount = len(repo.orders)
		outboxCount = len(repo.outboxEvents)
		repo.mu.Unlock()
		return
	}

	t.Run("20 concurrent calls with sufficient stock", func(t *testing.T) {
		created, badReq, other, finalA, finalB, ordersCount, outboxCount := runBurst(t, 25, 25)
		if created != 20 || badReq != 0 || other != 0 {
			t.Fatalf("counts = (201:%d, 400:%d, other:%d), want (20, 0, 0)", created, badReq, other)
		}
		if finalA != 5 || finalB != 5 {
			t.Fatalf("final stocks = (%d, %d), want (5, 5)", finalA, finalB)
		}
		if ordersCount != 20 || outboxCount != 20 {
			t.Fatalf("persisted = (orders:%d, outbox:%d), want (20, 20)", ordersCount, outboxCount)
		}
	})

	t.Run("20 concurrent calls with scarce stock never oversells", func(t *testing.T) {
		created, badReq, other, finalA, finalB, ordersCount, outboxCount := runBurst(t, 7, 7)
		if created != 7 || badReq != 13 || other != 0 {
			t.Fatalf("counts = (201:%d, 400:%d, other:%d), want (7, 13, 0)", created, badReq, other)
		}
		if finalA != 0 || finalB != 0 {
			t.Fatalf("final stocks = (%d, %d), want (0, 0)", finalA, finalB)
		}
		if ordersCount != 7 || outboxCount != 7 {
			t.Fatalf("persisted = (orders:%d, outbox:%d), want (7, 7)", ordersCount, outboxCount)
		}
	})

	t.Run("20 concurrent calls with asymmetric stock never oversells", func(t *testing.T) {
		created, badReq, other, finalA, finalB, ordersCount, outboxCount := runBurst(t, 5, 20)
		// Once Dish A hits 0, later goroutines see only Dish B in stock and place 1-item orders.
		// All 20 can succeed (5 with A+B, 15 with B only), leaving A=0, B=0 — OR some can race on A and get 400.
		if other != 0 || created+badReq != concurrency {
			t.Fatalf("counts = (201:%d, 400:%d, other:%d), want sum 20 and other=0", created, badReq, other)
		}
		if finalA < 0 || finalB < 0 {
			t.Fatalf("oversold! final stocks = (%d, %d)", finalA, finalB)
		}
		if finalA != 0 {
			t.Fatalf("expected Dish A depleted to 0, got %d", finalA)
		}
		if ordersCount != created || outboxCount != created {
			t.Fatalf("persisted = (orders:%d, outbox:%d), want %d", ordersCount, outboxCount, created)
		}
	})

	t.Run("20 simultaneous CreateOrder calls with asymmetric stock roll back atomically", func(t *testing.T) {
		_, st, ps, repo, _, _ := setupAtomicOrderRouter()
		demoMerchantID := uuid.New()
		storeID := uuid.New()
		pA := uuid.New()
		pB := uuid.New()

		st.stores[storeID] = &store.Store{ID: storeID, MerchantID: demoMerchantID, Name: "Atomic Bistro"}
		ps.products[pA] = &product.Product{ID: pA, StoreID: storeID, Name: "Dish A", Price: 1500, Stock: 5}
		ps.products[pB] = &product.Product{ID: pB, StoreID: storeID, Name: "Dish B", Price: 1200, Stock: 20}

		// Force all 20 goroutines to request BOTH pA and pB simultaneously (simulating TOCTOU race).
		start := make(chan struct{})
		errs := make([]error, concurrency)
		var wg sync.WaitGroup
		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				_, errs[idx] = repo.CreateOrder(context.Background(), &order.Order{
					ID:              uuid.New(),
					UserID:          uuid.MustParse(order.DemoCustomerID),
					StoreID:         storeID,
					MerchantID:      demoMerchantID,
					DeliveryAddress: "Mannerheimintie 14, Helsinki",
					TotalAmount:     2700,
					Status:          order.StatusPending,
					Items: []order.OrderItem{
						{ID: uuid.New(), ProductID: pA, ProductName: "Dish A", UnitPrice: 1500, Quantity: 1, Subtotal: 1500},
						{ID: uuid.New(), ProductID: pB, ProductName: "Dish B", UnitPrice: 1200, Quantity: 1, Subtotal: 1200},
					},
				})
			}(i)
		}
		close(start)
		wg.Wait()

		okCount, insufCount := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				okCount++
			case errors.Is(err, order.ErrInsufficientStock):
				insufCount++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}
		if okCount != 5 || insufCount != 15 {
			t.Fatalf("counts = (ok:%d, insufficient:%d), want (5, 15)", okCount, insufCount)
		}
		if gotA, gotB := ps.stockOf(pA), ps.stockOf(pB); gotA != 0 || gotB != 15 {
			t.Fatalf("final stocks = (%d, %d), want (0, 15) (atomic rollback)", gotA, gotB)
		}
		repo.mu.Lock()
		defer repo.mu.Unlock()
		if len(repo.orders) != 5 || len(repo.outboxEvents) != 5 {
			t.Fatalf("persisted = (orders:%d, outbox:%d), want (5, 5)", len(repo.orders), len(repo.outboxEvents))
		}
	})
}
