package product_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"foodeli/platform/middleware"
	"foodeli/platform/response"
	"foodeli/services/product"
	"foodeli/services/store"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// ======================================================================
// THREAD-SAFE IN-MEMORY MOCKS
// ======================================================================

type mockRepository struct {
	mu       sync.RWMutex
	products map[uuid.UUID]*product.Product

	createErr  error
	getByIDErr error
	listErr    error
	updateErr  error
	deleteErr  error
}

func newMockRepository() *mockRepository {
	return &mockRepository{
		products: make(map[uuid.UUID]*product.Product),
	}
}

func cloneProduct(p *product.Product) *product.Product {
	if p == nil {
		return nil
	}
	cp := *p
	if p.DeletedAt != nil {
		t := *p.DeletedAt
		cp.DeletedAt = &t
	}
	return &cp
}

func (m *mockRepository) seed(p *product.Product) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.products[p.ID] = cloneProduct(p)
}

func (m *mockRepository) getRaw(id uuid.UUID) (*product.Product, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.products[id]
	if !ok {
		return nil, false
	}
	return cloneProduct(p), true
}

func (m *mockRepository) Create(ctx context.Context, p *product.Product) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.createErr != nil {
		return m.createErr
	}
	now := time.Now().UTC()
	p.CreatedAt = now
	p.UpdatedAt = now
	m.products[p.ID] = cloneProduct(p)
	return nil
}

func (m *mockRepository) GetById(ctx context.Context, id uuid.UUID) (*product.Product, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.getByIDErr != nil {
		return nil, m.getByIDErr
	}
	p, ok := m.products[id]
	if !ok || p.DeletedAt != nil {
		return nil, product.ErrProductNotFound
	}
	return cloneProduct(p), nil
}

func (m *mockRepository) ListByStoreId(ctx context.Context, storeID uuid.UUID) ([]product.Product, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.listErr != nil {
		return nil, m.listErr
	}
	var out []product.Product
	for _, p := range m.products {
		if p.StoreID == storeID && p.DeletedAt == nil {
			out = append(out, *cloneProduct(p))
		}
	}
	return out, nil
}

func (m *mockRepository) Update(ctx context.Context, p *product.Product) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.updateErr != nil {
		return m.updateErr
	}
	existing, ok := m.products[p.ID]
	if !ok || existing.DeletedAt != nil {
		return product.ErrProductNotFound
	}
	now := time.Now().UTC()
	existing.Name = p.Name
	existing.Description = p.Description
	existing.Price = p.Price
	existing.Stock = p.Stock
	existing.UpdatedAt = now
	p.UpdatedAt = now
	return nil
}

func (m *mockRepository) Delete(ctx context.Context, id uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deleteErr != nil {
		return m.deleteErr
	}
	existing, ok := m.products[id]
	if !ok || existing.DeletedAt != nil {
		return product.ErrProductNotFound
	}
	now := time.Now().UTC()
	existing.DeletedAt = &now
	return nil
}

type mockStoreChecker struct {
	mu     sync.RWMutex
	stores map[uuid.UUID]*store.Store // keyed by merchantID
	errs   map[uuid.UUID]error        // optional per-merchant error
	err    error                      // optional global error
}

func newMockStoreChecker() *mockStoreChecker {
	return &mockStoreChecker{
		stores: make(map[uuid.UUID]*store.Store),
		errs:   make(map[uuid.UUID]error),
	}
}

func (m *mockStoreChecker) addStore(merchantID, storeID uuid.UUID) *store.Store {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := &store.Store{
		ID:         storeID,
		MerchantID: merchantID,
		Name:       "Test Store",
		Address:    "123 Main St",
	}
	m.stores[merchantID] = s
	cp := *s
	return &cp
}

func (m *mockStoreChecker) GetMerchantStore(ctx context.Context, merchantID uuid.UUID) (*store.Store, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.err != nil {
		return nil, m.err
	}
	if err, ok := m.errs[merchantID]; ok && err != nil {
		return nil, err
	}
	s, ok := m.stores[merchantID]
	if !ok {
		return nil, product.ErrStoreNotFound
	}
	cp := *s
	return &cp, nil
}

// ======================================================================
// HELPERS
// ======================================================================

const testJWTSecret = "product_test_secret_key"

func generateTestToken(userID uuid.UUID, role string) string {
	claims := middleware.JWTClaims{
		UserID: userID,
		Email:  "merchant@example.com",
		Role:   role,
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, err := token.SignedString([]byte(testJWTSecret))
	if err != nil {
		panic(err)
	}
	return s
}

func setupTestRouter(repo *mockRepository, sc *mockStoreChecker) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	svc := product.NewService(repo, sc)
	h := product.NewHandler(svc)
	v1 := r.Group("/api/v1")
	h.RegisterRoutes(v1, middleware.AuthMiddleware(testJWTSecret))
	return r
}

func newTestProduct(storeID uuid.UUID, name string, price int64, stock int) *product.Product {
	now := time.Now().UTC()
	return &product.Product{
		ID:          uuid.New(),
		StoreID:     storeID,
		Name:        name,
		Description: "Delicious test item",
		Price:       price,
		Stock:       stock,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
}

func doJSONRequest(r *gin.Engine, method, path, token string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		switch v := body.(type) {
		case string:
			buf.WriteString(v)
		default:
			_ = json.NewEncoder(&buf).Encode(v)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// ======================================================================
// SERVICE UNIT TESTS (TABLE-DRIVEN)
// ======================================================================

func TestProductService_CreateProduct(t *testing.T) {
	errDB := errors.New("db connection lost")
	merchantID := uuid.New()
	storeID := uuid.New()
	unknownMerchantID := uuid.New()

	tests := []struct {
		name       string
		merchantID uuid.UUID
		req        *product.CreateProductRequest
		setup      func(repo *mockRepository, sc *mockStoreChecker)
		wantErr    error
	}{
		{
			name:       "valid product",
			merchantID: merchantID,
			req: &product.CreateProductRequest{
				Name:        "Margherita Pizza",
				Description: "Fresh mozzarella and basil",
				Price:       1599,
				Stock:       25,
			},
		},
		{
			name:       "boundary price zero at service layer",
			merchantID: merchantID,
			req: &product.CreateProductRequest{
				Name:        "Free Sample",
				Description: "Promotional sample item",
				Price:       0,
				Stock:       100,
			},
		},
		{
			name:       "boundary max int64 price cents",
			merchantID: merchantID,
			req: &product.CreateProductRequest{
				Name:        "Gold Truffle Platter",
				Description: "Extremely expensive item",
				Price:       math.MaxInt64,
				Stock:       1,
			},
		},
		{
			name:       "boundary zero stock at service layer",
			merchantID: merchantID,
			req: &product.CreateProductRequest{
				Name:        "Out of Stock Burger",
				Description: "Currently unavailable",
				Price:       999,
				Stock:       0,
			},
		},
		{
			name:       "boundary max int32 stock",
			merchantID: merchantID,
			req: &product.CreateProductRequest{
				Name:        "Bulk Fries",
				Description: "Warehouse full of fries",
				Price:       299,
				Stock:       math.MaxInt32,
			},
		},
		{
			name:       "nonexistent store for merchant",
			merchantID: unknownMerchantID,
			req: &product.CreateProductRequest{
				Name:        "Orphan Dish",
				Description: "Should fail without store",
				Price:       500,
				Stock:       5,
			},
			wantErr: product.ErrStoreNotFound,
		},
		{
			name:       "store checker unexpected error",
			merchantID: merchantID,
			req: &product.CreateProductRequest{
				Name:        "Pasta",
				Description: "Creamy alfredo",
				Price:       1200,
				Stock:       10,
			},
			setup: func(_ *mockRepository, sc *mockStoreChecker) {
				sc.err = errDB
			},
			wantErr: errDB,
		},
		{
			name:       "repository create error propagated",
			merchantID: merchantID,
			req: &product.CreateProductRequest{
				Name:        "Salad",
				Description: "Garden fresh",
				Price:       799,
				Stock:       15,
			},
			setup: func(repo *mockRepository, _ *mockStoreChecker) {
				repo.createErr = errDB
			},
			wantErr: errDB,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMockRepository()
			sc := newMockStoreChecker()
			sc.addStore(merchantID, storeID)
			if tc.setup != nil {
				tc.setup(repo, sc)
			}
			svc := product.NewService(repo, sc)

			got, err := svc.CreateProduct(context.Background(), tc.merchantID, tc.req)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, err)
				}
				if got != nil {
					t.Fatalf("expected nil product on error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got == nil {
				t.Fatal("expected non-nil product")
			}
			if got.ID == uuid.Nil {
				t.Error("expected generated non-nil product ID")
			}
			if got.StoreID != storeID {
				t.Errorf("expected storeID %s, got %s", storeID, got.StoreID)
			}
			if got.Name != tc.req.Name || got.Description != tc.req.Description ||
				got.Price != tc.req.Price || got.Stock != tc.req.Stock {
				t.Errorf("product fields mismatch: got %+v, req %+v", got, tc.req)
			}
			if got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
				t.Error("expected timestamps to be populated")
			}
		})
	}
}

func TestProductService_GetProductById(t *testing.T) {
	errDB := errors.New("read timeout")
	storeID := uuid.New()
	active := newTestProduct(storeID, "Sushi Roll", 1450, 12)
	deleted := newTestProduct(storeID, "Old Roll", 900, 3)
	now := time.Now().UTC()
	deleted.DeletedAt = &now

	tests := []struct {
		name    string
		id      uuid.UUID
		setup   func(repo *mockRepository)
		wantErr error
		wantID  uuid.UUID
	}{
		{
			name:   "existing active product",
			id:     active.ID,
			wantID: active.ID,
		},
		{
			name:    "nonexistent product",
			id:      uuid.New(),
			wantErr: product.ErrProductNotFound,
		},
		{
			name:    "soft-deleted product returns not found",
			id:      deleted.ID,
			wantErr: product.ErrProductNotFound,
		},
		{
			name: "repository error propagated",
			id:   active.ID,
			setup: func(repo *mockRepository) {
				repo.getByIDErr = errDB
			},
			wantErr: errDB,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMockRepository()
			repo.seed(active)
			repo.seed(deleted)
			if tc.setup != nil {
				tc.setup(repo)
			}
			svc := product.NewService(repo, newMockStoreChecker())

			got, err := svc.GetProductById(context.Background(), tc.id)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, err)
				}
				if got != nil {
					t.Fatalf("expected nil product, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.ID != tc.wantID {
				t.Errorf("expected ID %s, got %s", tc.wantID, got.ID)
			}
		})
	}
}

func TestProductService_ListProductsByStoreId(t *testing.T) {
	errDB := errors.New("query failed")
	storeA := uuid.New()
	storeB := uuid.New()
	emptyStore := uuid.New()
	deletedOnlyStore := uuid.New()

	p1 := newTestProduct(storeA, "Taco", 499, 50)
	p2 := newTestProduct(storeA, "Burrito", 899, 30)
	p3 := newTestProduct(storeA, "Deleted Taco", 399, 10)
	p4 := newTestProduct(storeB, "Ramen", 1299, 20)
	p5 := newTestProduct(deletedOnlyStore, "Deleted Ramen", 1199, 5)
	now := time.Now().UTC()
	p3.DeletedAt = &now
	p5.DeletedAt = &now

	tests := []struct {
		name      string
		storeID   uuid.UUID
		setup     func(repo *mockRepository)
		wantCount int
		wantErr   error
	}{
		{
			name:      "filters by store and excludes soft-deleted",
			storeID:   storeA,
			wantCount: 2,
		},
		{
			name:      "other store isolated",
			storeID:   storeB,
			wantCount: 1,
		},
		{
			name:      "store with no products",
			storeID:   emptyStore,
			wantCount: 0,
		},
		{
			name:      "store with only soft-deleted products",
			storeID:   deletedOnlyStore,
			wantCount: 0,
		},
		{
			name:    "repository error propagated",
			storeID: storeA,
			setup: func(repo *mockRepository) {
				repo.listErr = errDB
			},
			wantErr: errDB,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMockRepository()
			for _, p := range []*product.Product{p1, p2, p3, p4, p5} {
				repo.seed(p)
			}
			if tc.setup != nil {
				tc.setup(repo)
			}
			svc := product.NewService(repo, newMockStoreChecker())

			got, err := svc.ListProductsByStoreId(context.Background(), tc.storeID)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != tc.wantCount {
				t.Fatalf("expected %d products, got %d: %+v", tc.wantCount, len(got), got)
			}
			for _, item := range got {
				if item.StoreID != tc.storeID {
					t.Errorf("got product from wrong store: %s", item.StoreID)
				}
				if item.DeletedAt != nil {
					t.Errorf("got soft-deleted product: %s", item.ID)
				}
			}
		})
	}
}

func TestProductService_UpdateProduct(t *testing.T) {
	errDB := errors.New("update failed")
	ownerMerchant := uuid.New()
	ownerStore := uuid.New()
	otherMerchant := uuid.New()
	otherStore := uuid.New()
	noStoreMerchant := uuid.New()

	tests := []struct {
		name           string
		merchantID     uuid.UUID
		targetDeleted  bool
		targetMissing  bool
		req            *product.UpdateProductRequest
		setup          func(repo *mockRepository, sc *mockStoreChecker)
		wantErr        error
		wantUnmodified bool
	}{
		{
			name:       "owner updates product successfully",
			merchantID: ownerMerchant,
			req: &product.UpdateProductRequest{
				Name:        "Updated Pizza",
				Description: "Extra cheese",
				Price:       1899,
				Stock:       40,
			},
		},
		{
			name:       "boundary price zero and stock zero at service layer",
			merchantID: ownerMerchant,
			req: &product.UpdateProductRequest{
				Name:        "Free Pizza",
				Description: "Zero price and stock",
				Price:       0,
				Stock:       0,
			},
		},
		{
			name:       "boundary max int64 price cents",
			merchantID: ownerMerchant,
			req: &product.UpdateProductRequest{
				Name:        "Luxury Pizza",
				Description: "Max int64 cents",
				Price:       math.MaxInt64,
				Stock:       math.MaxInt32,
			},
		},
		{
			name:       "cross-merchant unauthorized update returns ErrUnauthorizedProductAccess",
			merchantID: otherMerchant,
			req: &product.UpdateProductRequest{
				Name:        "Hijacked Name",
				Description: "Malicious edit",
				Price:       1,
				Stock:       1,
			},
			wantErr:        product.ErrUnauthorizedProductAccess,
			wantUnmodified: true,
		},
		{
			name:           "nonexistent product returns not found",
			merchantID:     ownerMerchant,
			targetMissing:  true,
			req:            &product.UpdateProductRequest{Name: "Ghost", Description: "Missing", Price: 100, Stock: 1},
			wantErr:        product.ErrProductNotFound,
			wantUnmodified: true,
		},
		{
			name:           "soft-deleted product returns not found",
			merchantID:     ownerMerchant,
			targetDeleted:  true,
			req:            &product.UpdateProductRequest{Name: "Zombie", Description: "Deleted", Price: 100, Stock: 1},
			wantErr:        product.ErrProductNotFound,
			wantUnmodified: true,
		},
		{
			name:           "merchant without store returns ErrStoreNotFound",
			merchantID:     noStoreMerchant,
			req:            &product.UpdateProductRequest{Name: "No Store", Description: "Should fail", Price: 100, Stock: 1},
			wantErr:        product.ErrStoreNotFound,
			wantUnmodified: true,
		},
		{
			name:       "store checker error propagated",
			merchantID: ownerMerchant,
			req:        &product.UpdateProductRequest{Name: "Valid", Description: "Valid desc", Price: 100, Stock: 1},
			setup: func(_ *mockRepository, sc *mockStoreChecker) {
				sc.err = errDB
			},
			wantErr:        errDB,
			wantUnmodified: true,
		},
		{
			name:       "repo GetById error propagated",
			merchantID: ownerMerchant,
			req:        &product.UpdateProductRequest{Name: "Valid", Description: "Valid desc", Price: 100, Stock: 1},
			setup: func(repo *mockRepository, _ *mockStoreChecker) {
				repo.getByIDErr = errDB
			},
			wantErr:        errDB,
			wantUnmodified: true,
		},
		{
			name:       "repo Update error propagated",
			merchantID: ownerMerchant,
			req:        &product.UpdateProductRequest{Name: "Valid", Description: "Valid desc", Price: 100, Stock: 1},
			setup: func(repo *mockRepository, _ *mockStoreChecker) {
				repo.updateErr = errDB
			},
			wantErr:        errDB,
			wantUnmodified: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMockRepository()
			sc := newMockStoreChecker()
			sc.addStore(ownerMerchant, ownerStore)
			sc.addStore(otherMerchant, otherStore)

			orig := newTestProduct(ownerStore, "Original Pizza", 1299, 10)
			if tc.targetDeleted {
				now := time.Now().UTC()
				orig.DeletedAt = &now
			}
			productID := orig.ID
			if tc.targetMissing {
				productID = uuid.New()
			} else {
				repo.seed(orig)
			}

			if tc.setup != nil {
				tc.setup(repo, sc)
			}

			svc := product.NewService(repo, sc)
			got, err := svc.UpdateProduct(context.Background(), tc.merchantID, productID, tc.req)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v (product=%+v)", tc.wantErr, err, got)
				}
				if got != nil {
					t.Fatalf("expected nil product on error, got %+v", got)
				}
				if tc.wantUnmodified && !tc.targetMissing {
					raw, ok := repo.getRaw(orig.ID)
					if !ok {
						t.Fatal("expected original product to remain in repo")
					}
					if raw.Name != orig.Name || raw.Price != orig.Price || raw.Stock != orig.Stock {
						t.Errorf("product was unexpectedly modified: got %+v, want %+v", raw, orig)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got == nil {
				t.Fatal("expected non-nil product")
			}
			if got.Name != tc.req.Name || got.Description != tc.req.Description ||
				got.Price != tc.req.Price || got.Stock != tc.req.Stock {
				t.Errorf("updated product mismatch: got %+v, req %+v", got, tc.req)
			}
			raw, _ := repo.getRaw(orig.ID)
			if raw.Name != tc.req.Name || raw.Price != tc.req.Price || raw.Stock != tc.req.Stock {
				t.Errorf("persisted product mismatch: got %+v, req %+v", raw, tc.req)
			}
		})
	}
}

func TestProductService_DeleteProduct(t *testing.T) {
	errDB := errors.New("delete failed")
	ownerMerchant := uuid.New()
	ownerStore := uuid.New()
	otherMerchant := uuid.New()
	otherStore := uuid.New()
	noStoreMerchant := uuid.New()

	tests := []struct {
		name          string
		merchantID    uuid.UUID
		targetMissing bool
		targetDeleted bool
		setup         func(repo *mockRepository, sc *mockStoreChecker)
		wantErr       error
		wantDeleted   bool
	}{
		{
			name:        "owner soft-deletes product",
			merchantID:  ownerMerchant,
			wantDeleted: true,
		},
		{
			name:          "already soft-deleted product returns not found",
			merchantID:    ownerMerchant,
			targetDeleted: true,
			wantErr:       product.ErrProductNotFound,
			wantDeleted:   true,
		},
		{
			name:          "nonexistent product returns not found",
			merchantID:    ownerMerchant,
			targetMissing: true,
			wantErr:       product.ErrProductNotFound,
		},
		{
			name:        "cross-merchant unauthorized delete blocked",
			merchantID:  otherMerchant,
			wantErr:     product.ErrUnauthorizedProductAccess,
			wantDeleted: false,
		},
		{
			name:        "merchant without store returns ErrUnauthorizedProductAccess",
			merchantID:  noStoreMerchant,
			wantErr:     product.ErrUnauthorizedProductAccess,
			wantDeleted: false,
		},
		{
			name:       "store checker error maps to ErrUnauthorizedProductAccess",
			merchantID: ownerMerchant,
			setup: func(_ *mockRepository, sc *mockStoreChecker) {
				sc.err = errDB
			},
			wantErr:     product.ErrUnauthorizedProductAccess,
			wantDeleted: false,
		},
		{
			name:       "repo GetById error propagated",
			merchantID: ownerMerchant,
			setup: func(repo *mockRepository, _ *mockStoreChecker) {
				repo.getByIDErr = errDB
			},
			wantErr:     errDB,
			wantDeleted: false,
		},
		{
			name:       "repo Delete error propagated",
			merchantID: ownerMerchant,
			setup: func(repo *mockRepository, _ *mockStoreChecker) {
				repo.deleteErr = errDB
			},
			wantErr:     errDB,
			wantDeleted: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMockRepository()
			sc := newMockStoreChecker()
			sc.addStore(ownerMerchant, ownerStore)
			sc.addStore(otherMerchant, otherStore)

			orig := newTestProduct(ownerStore, "Temp Dish", 799, 5)
			if tc.targetDeleted {
				now := time.Now().UTC()
				orig.DeletedAt = &now
			}
			productID := orig.ID
			if tc.targetMissing {
				productID = uuid.New()
			} else {
				repo.seed(orig)
			}

			if tc.setup != nil {
				tc.setup(repo, sc)
			}

			svc := product.NewService(repo, sc)
			err := svc.DeleteProduct(context.Background(), tc.merchantID, productID)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, err)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if !tc.targetMissing {
				raw, ok := repo.getRaw(orig.ID)
				if !ok {
					t.Fatal("expected soft-deleted record to remain in repo")
				}
				if tc.wantDeleted && raw.DeletedAt == nil {
					t.Error("expected DeletedAt to be set")
				}
				if !tc.wantDeleted && raw.DeletedAt != nil {
					t.Error("expected DeletedAt to remain nil")
				}
			}

			if tc.wantErr == nil {
				if _, getErr := svc.GetProductById(context.Background(), productID); !errors.Is(getErr, product.ErrProductNotFound) {
					t.Errorf("expected ErrProductNotFound after delete, got %v", getErr)
				}
			}
		})
	}
}

// ======================================================================
// HTTP HANDLER UNIT TESTS (TABLE-DRIVEN)
// ======================================================================

func TestHandler_Routes(t *testing.T) {
	errDB := errors.New("internal database failure")
	ownerMerchant := uuid.New()
	ownerStore := uuid.New()
	otherMerchant := uuid.New()
	otherStore := uuid.New()
	noStoreMerchant := uuid.New()

	ownerToken := generateTestToken(ownerMerchant, "merchant")
	otherToken := generateTestToken(otherMerchant, "merchant")
	noStoreToken := generateTestToken(noStoreMerchant, "merchant")

	existingID := uuid.New()
	deletedID := uuid.New()
	missingID := uuid.New()

	tests := []struct {
		name       string
		method     string
		path       string
		token      string
		body       any
		setup      func(repo *mockRepository, sc *mockStoreChecker)
		wantStatus int
		wantOK     bool
	}{
		// GET /products/:id
		{
			name:       "GET product by id 200",
			method:     http.MethodGet,
			path:       "/api/v1/products/" + existingID.String(),
			wantStatus: http.StatusOK,
			wantOK:     true,
		},
		{
			name:       "GET product invalid uuid 400",
			method:     http.MethodGet,
			path:       "/api/v1/products/not-a-uuid",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "GET nonexistent product 404",
			method:     http.MethodGet,
			path:       "/api/v1/products/" + missingID.String(),
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "GET soft-deleted product 404",
			method:     http.MethodGet,
			path:       "/api/v1/products/" + deletedID.String(),
			wantStatus: http.StatusNotFound,
		},
		{
			name:   "GET product internal error 500",
			method: http.MethodGet,
			path:   "/api/v1/products/" + existingID.String(),
			setup: func(repo *mockRepository, _ *mockStoreChecker) {
				repo.getByIDErr = errDB
			},
			wantStatus: http.StatusInternalServerError,
		},

		// GET /products/store/:storeId
		{
			name:       "LIST products by store 200",
			method:     http.MethodGet,
			path:       "/api/v1/products/store/" + ownerStore.String(),
			wantStatus: http.StatusOK,
			wantOK:     true,
		},
		{
			name:       "LIST products empty store 200",
			method:     http.MethodGet,
			path:       "/api/v1/products/store/" + otherStore.String(),
			wantStatus: http.StatusOK,
			wantOK:     true,
		},
		{
			name:       "LIST products invalid store uuid 400",
			method:     http.MethodGet,
			path:       "/api/v1/products/store/invalid-uuid",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:   "LIST products store not found 404",
			method: http.MethodGet,
			path:   "/api/v1/products/store/" + ownerStore.String(),
			setup: func(repo *mockRepository, _ *mockStoreChecker) {
				repo.listErr = product.ErrStoreNotFound
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name:   "LIST products internal error 500",
			method: http.MethodGet,
			path:   "/api/v1/products/store/" + ownerStore.String(),
			setup: func(repo *mockRepository, _ *mockStoreChecker) {
				repo.listErr = errDB
			},
			wantStatus: http.StatusInternalServerError,
		},

		// POST /products
		{
			name:   "POST create product 201",
			method: http.MethodPost,
			path:   "/api/v1/products",
			token:  ownerToken,
			body: product.CreateProductRequest{
				Name:        "Neapolitan Pizza",
				Description: "Wood-fired classic",
				Price:       1699,
				Stock:       20,
			},
			wantStatus: http.StatusCreated,
			wantOK:     true,
		},
		{
			name:       "POST create product missing auth 401",
			method:     http.MethodPost,
			path:       "/api/v1/products",
			body:       product.CreateProductRequest{Name: "Pizza", Description: "Cheese", Price: 1000, Stock: 5},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "POST create product invalid token 401",
			method:     http.MethodPost,
			path:       "/api/v1/products",
			token:      "invalid.jwt.token",
			body:       product.CreateProductRequest{Name: "Pizza", Description: "Cheese", Price: 1000, Stock: 5},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "POST create product malformed json 400",
			method:     http.MethodPost,
			path:       "/api/v1/products",
			token:      ownerToken,
			body:       `{"name":"Pizza",`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:   "POST create product zero price validation 400",
			method: http.MethodPost,
			path:   "/api/v1/products",
			token:  ownerToken,
			body: map[string]any{
				"name":        "Free Pizza",
				"description": "Invalid zero price",
				"price":       0,
				"stock":       5,
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:   "POST create product zero stock validation 400",
			method: http.MethodPost,
			path:   "/api/v1/products",
			token:  ownerToken,
			body: map[string]any{
				"name":        "Empty Pizza",
				"description": "Invalid zero stock",
				"price":       500,
				"stock":       0,
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:   "POST create product short name validation 400",
			method: http.MethodPost,
			path:   "/api/v1/products",
			token:  ownerToken,
			body: map[string]any{
				"name":        "A",
				"description": "Too short name",
				"price":       500,
				"stock":       1,
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "POST create product store not found 404",
			method:     http.MethodPost,
			path:       "/api/v1/products",
			token:      noStoreToken,
			body:       product.CreateProductRequest{Name: "Pizza", Description: "Cheese", Price: 1000, Stock: 5},
			wantStatus: http.StatusNotFound,
		},
		{
			name:   "POST create product internal error 500",
			method: http.MethodPost,
			path:   "/api/v1/products",
			token:  ownerToken,
			body:   product.CreateProductRequest{Name: "Pizza", Description: "Cheese", Price: 1000, Stock: 5},
			setup: func(repo *mockRepository, _ *mockStoreChecker) {
				repo.createErr = errDB
			},
			wantStatus: http.StatusInternalServerError,
		},

		// PUT /products/:id
		{
			name:   "PUT update product 200",
			method: http.MethodPut,
			path:   "/api/v1/products/" + existingID.String(),
			token:  ownerToken,
			body: product.UpdateProductRequest{
				Name:        "Updated Dish",
				Description: "Updated description",
				Price:       2199,
				Stock:       15,
			},
			wantStatus: http.StatusOK,
			wantOK:     true,
		},
		{
			name:       "PUT update product missing auth 401",
			method:     http.MethodPut,
			path:       "/api/v1/products/" + existingID.String(),
			body:       product.UpdateProductRequest{Name: "Updated", Description: "Desc", Price: 100, Stock: 1},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "PUT update product invalid uuid 400",
			method:     http.MethodPut,
			path:       "/api/v1/products/bad-uuid",
			token:      ownerToken,
			body:       product.UpdateProductRequest{Name: "Updated", Description: "Desc", Price: 100, Stock: 1},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "PUT update product malformed json 400",
			method:     http.MethodPut,
			path:       "/api/v1/products/" + existingID.String(),
			token:      ownerToken,
			body:       `{invalid`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:   "PUT update product invalid price 400",
			method: http.MethodPut,
			path:   "/api/v1/products/" + existingID.String(),
			token:  ownerToken,
			body: map[string]any{
				"name":        "Updated",
				"description": "Valid desc",
				"price":       -5,
				"stock":       2,
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:   "PUT update product invalid stock 400",
			method: http.MethodPut,
			path:   "/api/v1/products/" + existingID.String(),
			token:  ownerToken,
			body: map[string]any{
				"name":        "Updated",
				"description": "Valid desc",
				"price":       500,
				"stock":       0,
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "PUT update product cross-merchant unauthorized 401",
			method:     http.MethodPut,
			path:       "/api/v1/products/" + existingID.String(),
			token:      otherToken,
			body:       product.UpdateProductRequest{Name: "Hijack", Description: "Nope", Price: 100, Stock: 1},
			wantStatus: http.StatusUnauthorized, // handler currently returns 401 for ErrUnauthorizedProductAccess
		},
		{
			name:       "PUT update nonexistent product 404",
			method:     http.MethodPut,
			path:       "/api/v1/products/" + missingID.String(),
			token:      ownerToken,
			body:       product.UpdateProductRequest{Name: "Missing", Description: "Nope", Price: 100, Stock: 1},
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "PUT update product merchant without store returns 500",
			method:     http.MethodPut,
			path:       "/api/v1/products/" + existingID.String(),
			token:      noStoreToken,
			body:       product.UpdateProductRequest{Name: "NoStore", Description: "Unmapped ErrStoreNotFound", Price: 100, Stock: 1},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name:   "PUT update product internal error 500",
			method: http.MethodPut,
			path:   "/api/v1/products/" + existingID.String(),
			token:  ownerToken,
			body:   product.UpdateProductRequest{Name: "Err", Description: "Fail", Price: 100, Stock: 1},
			setup: func(repo *mockRepository, _ *mockStoreChecker) {
				repo.updateErr = errDB
			},
			wantStatus: http.StatusInternalServerError,
		},

		// DELETE /products/:id
		{
			name:       "DELETE product 200",
			method:     http.MethodDelete,
			path:       "/api/v1/products/" + existingID.String(),
			token:      ownerToken,
			wantStatus: http.StatusOK,
			wantOK:     true,
		},
		{
			name:       "DELETE product missing auth 401",
			method:     http.MethodDelete,
			path:       "/api/v1/products/" + existingID.String(),
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "DELETE product invalid uuid 400",
			method:     http.MethodDelete,
			path:       "/api/v1/products/bad-id",
			token:      ownerToken,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "DELETE product cross-merchant forbidden 403",
			method:     http.MethodDelete,
			path:       "/api/v1/products/" + existingID.String(),
			token:      otherToken,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "DELETE nonexistent product 404",
			method:     http.MethodDelete,
			path:       "/api/v1/products/" + missingID.String(),
			token:      ownerToken,
			wantStatus: http.StatusNotFound,
		},
		{
			name:   "DELETE product internal error 500",
			method: http.MethodDelete,
			path:   "/api/v1/products/" + existingID.String(),
			token:  ownerToken,
			setup: func(repo *mockRepository, _ *mockStoreChecker) {
				repo.deleteErr = errDB
			},
			wantStatus: http.StatusInternalServerError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMockRepository()
			sc := newMockStoreChecker()
			sc.addStore(ownerMerchant, ownerStore)
			sc.addStore(otherMerchant, otherStore)

			now := time.Now().UTC()
			repo.seed(&product.Product{
				ID:          existingID,
				StoreID:     ownerStore,
				Name:        "Existing Dish",
				Description: "Seeded product",
				Price:       1500,
				Stock:       10,
				CreatedAt:   now,
				UpdatedAt:   now,
			})
			repo.seed(&product.Product{
				ID:          deletedID,
				StoreID:     ownerStore,
				Name:        "Deleted Dish",
				Description: "Soft deleted",
				Price:       1000,
				Stock:       1,
				CreatedAt:   now,
				UpdatedAt:   now,
				DeletedAt:   &now,
			})

			if tc.setup != nil {
				tc.setup(repo, sc)
			}

			r := setupTestRouter(repo, sc)
			rec := doJSONRequest(r, tc.method, tc.path, tc.token, tc.body)

			if rec.Code != tc.wantStatus {
				t.Fatalf("expected status %d, got %d; body=%s", tc.wantStatus, rec.Code, rec.Body.String())
			}

			var env response.Response
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("failed to unmarshal response envelope: %v; body=%s", err, rec.Body.String())
			}
			if env.Success != tc.wantOK {
				t.Errorf("expected success=%v, got %v; body=%s", tc.wantOK, env.Success, rec.Body.String())
			}
		})
	}
}

func TestHandler_MissingUserIDInContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := newMockRepository()
	sc := newMockStoreChecker()
	h := product.NewHandler(product.NewService(repo, sc))

	tests := []struct {
		name   string
		method string
		target string
		call   func(c *gin.Context)
	}{
		{
			name:   "CreateProduct without user id",
			method: http.MethodPost,
			target: "/api/v1/products",
			call:   h.CreateProduct,
		},
		{
			name:   "UpdateProduct without user id",
			method: http.MethodPut,
			target: "/api/v1/products/" + uuid.New().String(),
			call:   h.UpdateProduct,
		},
		{
			name:   "DeleteProduct without user id",
			method: http.MethodDelete,
			target: "/api/v1/products/" + uuid.New().String(),
			call:   h.DeleteProduct,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(tc.method, tc.target, nil)
			tc.call(c)

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401, got %d; body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

// ======================================================================
// CONCURRENCY STRESS TESTS (RUN WITH -race)
// ======================================================================

func TestProductService_ConcurrencyStress(t *testing.T) {
	repo := newMockRepository()
	sc := newMockStoreChecker()

	const numMerchants = 4
	const workersPerMerchant = 10
	const opsPerWorker = 15

	merchants := make([]uuid.UUID, numMerchants)
	stores := make([]uuid.UUID, numMerchants)
	for i := 0; i < numMerchants; i++ {
		merchants[i] = uuid.New()
		stores[i] = uuid.New()
		sc.addStore(merchants[i], stores[i])
	}

	svc := product.NewService(repo, sc)
	ctx := context.Background()

	// Pre-seed products per store for shared concurrent reads/updates/deletes.
	var seedMu sync.Mutex
	seedIDs := make([][]uuid.UUID, numMerchants)
	for m := 0; m < numMerchants; m++ {
		for j := 0; j < 5; j++ {
			p, err := svc.CreateProduct(ctx, merchants[m], &product.CreateProductRequest{
				Name:        fmt.Sprintf("Seed-%d-%d", m, j),
				Description: "Initial seed item",
				Price:       1000 + int64(j),
				Stock:       50,
			})
			if err != nil {
				t.Fatalf("seed CreateProduct failed: %v", err)
			}
			seedIDs[m] = append(seedIDs[m], p.ID)
		}
	}

	var wg sync.WaitGroup
	errCh := make(chan error, numMerchants*workersPerMerchant*opsPerWorker)

	for m := 0; m < numMerchants; m++ {
		otherM := (m + 1) % numMerchants
		for w := 0; w < workersPerMerchant; w++ {
			wg.Add(1)
			go func(merchantIdx, otherIdx, workerIdx int) {
				defer wg.Done()
				merchantID := merchants[merchantIdx]
				storeID := stores[merchantIdx]
				otherMerchantID := merchants[otherIdx]

				for i := 0; i < opsPerWorker; i++ {
					// Create
					created, err := svc.CreateProduct(ctx, merchantID, &product.CreateProductRequest{
						Name:        fmt.Sprintf("Item-%d-%d-%d", merchantIdx, workerIdx, i),
						Description: "Concurrent item",
						Price:       int64(500 + i),
						Stock:       10 + i,
					})
					if err != nil {
						errCh <- fmt.Errorf("CreateProduct failed: %w", err)
						return
					}

					// Read own created product
					if _, err := svc.GetProductById(ctx, created.ID); err != nil {
						errCh <- fmt.Errorf("GetProductById failed: %w", err)
						return
					}

					// List own store products
					if _, err := svc.ListProductsByStoreId(ctx, storeID); err != nil {
						errCh <- fmt.Errorf("ListProductsByStoreId failed: %w", err)
						return
					}

					// Cross-merchant unauthorized update MUST fail with ErrUnauthorizedProductAccess
					if _, err := svc.UpdateProduct(ctx, otherMerchantID, created.ID, &product.UpdateProductRequest{
						Name:        "Cross-Tenant Attack",
						Description: "Must be rejected",
						Price:       1,
						Stock:       1,
					}); !errors.Is(err, product.ErrUnauthorizedProductAccess) {
						errCh <- fmt.Errorf("expected ErrUnauthorizedProductAccess on cross-merchant update, got %v", err)
						return
					}

					// Cross-merchant unauthorized delete MUST fail with ErrUnauthorizedProductAccess
					if err := svc.DeleteProduct(ctx, otherMerchantID, created.ID); !errors.Is(err, product.ErrUnauthorizedProductAccess) {
						errCh <- fmt.Errorf("expected ErrUnauthorizedProductAccess on cross-merchant delete, got %v", err)
						return
					}

					// Authorized update on own created product
					if _, err := svc.UpdateProduct(ctx, merchantID, created.ID, &product.UpdateProductRequest{
						Name:        fmt.Sprintf("Updated-%d-%d-%d", merchantIdx, workerIdx, i),
						Description: "Updated concurrent item",
						Price:       int64(900 + i),
						Stock:       20 + i,
					}); err != nil {
						errCh <- fmt.Errorf("UpdateProduct failed: %w", err)
						return
					}

					// Contended update/read on shared seeded product
					seedMu.Lock()
					targetID := seedIDs[merchantIdx][i%len(seedIDs[merchantIdx])]
					seedMu.Unlock()
					if _, err := svc.UpdateProduct(ctx, merchantID, targetID, &product.UpdateProductRequest{
						Name:        "Shared Update",
						Description: "Contended",
						Price:       2000,
						Stock:       100,
					}); err != nil && !errors.Is(err, product.ErrProductNotFound) {
						errCh <- fmt.Errorf("contended UpdateProduct failed: %w", err)
						return
					}

					// Delete own created product and verify lookup fails
					if err := svc.DeleteProduct(ctx, merchantID, created.ID); err != nil {
						errCh <- fmt.Errorf("DeleteProduct failed: %w", err)
						return
					}
					if _, err := svc.GetProductById(ctx, created.ID); !errors.Is(err, product.ErrProductNotFound) {
						errCh <- fmt.Errorf("expected ErrProductNotFound after delete, got %v", err)
						return
					}
				}
			}(m, otherM, w)
		}
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

func TestHandler_ConcurrencyStress(t *testing.T) {
	repo := newMockRepository()
	sc := newMockStoreChecker()
	ownerMerchant := uuid.New()
	ownerStore := uuid.New()
	otherMerchant := uuid.New()
	otherStore := uuid.New()
	sc.addStore(ownerMerchant, ownerStore)
	sc.addStore(otherMerchant, otherStore)

	ownerToken := generateTestToken(ownerMerchant, "merchant")
	otherToken := generateTestToken(otherMerchant, "merchant")
	r := setupTestRouter(repo, sc)

	const goroutines = 32
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*4)

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			// POST create
			createRec := doJSONRequest(r, http.MethodPost, "/api/v1/products", ownerToken, product.CreateProductRequest{
				Name:        fmt.Sprintf("HTTP Dish %d", idx),
				Description: "Created concurrently via HTTP",
				Price:       1250,
				Stock:       10,
			})
			if createRec.Code != http.StatusCreated {
				errCh <- fmt.Errorf("POST expected 201, got %d: %s", createRec.Code, createRec.Body.String())
				return
			}

			var createdEnv struct {
				Success bool            `json:"success"`
				Data    product.Product `json:"data"`
			}
			if err := json.Unmarshal(createRec.Body.Bytes(), &createdEnv); err != nil {
				errCh <- fmt.Errorf("unmarshal POST response: %w", err)
				return
			}
			pid := createdEnv.Data.ID.String()

			// GET by id
			getRec := doJSONRequest(r, http.MethodGet, "/api/v1/products/"+pid, "", nil)
			if getRec.Code != http.StatusOK {
				errCh <- fmt.Errorf("GET expected 200, got %d: %s", getRec.Code, getRec.Body.String())
				return
			}

			// GET list by store
			listRec := doJSONRequest(r, http.MethodGet, "/api/v1/products/store/"+ownerStore.String(), "", nil)
			if listRec.Code != http.StatusOK {
				errCh <- fmt.Errorf("LIST expected 200, got %d: %s", listRec.Code, listRec.Body.String())
				return
			}

			// Cross-merchant PUT -> 401
			unauthPutRec := doJSONRequest(r, http.MethodPut, "/api/v1/products/"+pid, otherToken, product.UpdateProductRequest{
				Name:        "Attack",
				Description: "Unauthorized",
				Price:       100,
				Stock:       1,
			})
			if unauthPutRec.Code != http.StatusUnauthorized {
				errCh <- fmt.Errorf("cross-merchant PUT expected 401, got %d: %s", unauthPutRec.Code, unauthPutRec.Body.String())
				return
			}

			// Owner PUT -> 200
			putRec := doJSONRequest(r, http.MethodPut, "/api/v1/products/"+pid, ownerToken, product.UpdateProductRequest{
				Name:        fmt.Sprintf("HTTP Dish %d Updated", idx),
				Description: "Updated concurrently via HTTP",
				Price:       1450,
				Stock:       20,
			})
			if putRec.Code != http.StatusOK {
				errCh <- fmt.Errorf("PUT expected 200, got %d: %s", putRec.Code, putRec.Body.String())
				return
			}

			// Cross-merchant DELETE -> 403
			unauthDelRec := doJSONRequest(r, http.MethodDelete, "/api/v1/products/"+pid, otherToken, nil)
			if unauthDelRec.Code != http.StatusForbidden {
				errCh <- fmt.Errorf("cross-merchant DELETE expected 403, got %d: %s", unauthDelRec.Code, unauthDelRec.Body.String())
				return
			}

			// Owner DELETE -> 200
			delRec := doJSONRequest(r, http.MethodDelete, "/api/v1/products/"+pid, ownerToken, nil)
			if delRec.Code != http.StatusOK {
				errCh <- fmt.Errorf("DELETE expected 200, got %d: %s", delRec.Code, delRec.Body.String())
				return
			}
		}(i)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}
