package infakt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProductService_List(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected GET, got %s", r.Method)
		}
		if r.URL.Path != "/v3/products.json" {
			t.Errorf("expected path /v3/products.json, got %s", r.URL.Path)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(productListRoot{
			MetaInfo: MetaInfo{Count: 2, TotalCount: 2},
			Entities: []Product{
				{ID: 1, Name: "Hosting"},
				{ID: 2, Name: "Domain"},
			},
		})
	}))
	defer ts.Close()

	c := newTestClient("key", WithBaseURL(ts.URL))
	products, meta, err := c.Products.List(context.Background(), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(products) != 2 {
		t.Errorf("expected 2 products, got %d", len(products))
	}
	if meta.TotalCount != 2 {
		t.Errorf("expected TotalCount 2, got %d", meta.TotalCount)
	}
}

func TestProductService_Get(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v3/products/10.json" {
			t.Errorf("expected path /v3/products/10.json, got %s", r.URL.Path)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Product{
			ID:   10,
			Name: "Consulting",
		})
	}))
	defer ts.Close()

	c := newTestClient("key", WithBaseURL(ts.URL))
	product, err := c.Products.Get(context.Background(), 10)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if product.Name != "Consulting" {
		t.Errorf("expected Name %q, got %q", "Consulting", product.Name)
	}
}

func TestProductService_Create(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(Product{
			ID:   50,
			Name: "New Product",
		})
	}))
	defer ts.Close()

	c := newTestClient("key", WithBaseURL(ts.URL))
	product, err := c.Products.Create(context.Background(), &ProductRequest{
		Name:         String("New Product"),
		UnitNetPrice: Int(10000),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if product.ID != 50 {
		t.Errorf("expected ID 50, got %d", product.ID)
	}
}

func TestProductService_Update(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Errorf("expected PUT, got %s", r.Method)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Product{
			ID:   10,
			Name: "Updated Product",
		})
	}))
	defer ts.Close()

	c := newTestClient("key", WithBaseURL(ts.URL))
	product, err := c.Products.Update(context.Background(), 10, &ProductRequest{
		Name: String("Updated Product"),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if product.Name != "Updated Product" {
		t.Errorf("expected Name %q, got %q", "Updated Product", product.Name)
	}
}

func TestProductService_NilRequestSendsNoRequest(t *testing.T) {
	ctx := context.Background()
	var requested bool
	c := newTestClient("key", WithHTTPClient(&http.Client{Transport: regressionTransport(func(*http.Request) (*http.Response, error) {
		requested = true
		return nil, errors.New("unexpected request")
	})}))
	defer c.Close()

	tests := []struct {
		name string
		call func() (*Product, error)
	}{
		{name: "Create", call: func() (*Product, error) { return c.Products.Create(ctx, nil) }},
		{name: "Update", call: func() (*Product, error) { return c.Products.Update(ctx, 10, nil) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requested = false
			product, err := tt.call()
			if err == nil {
				t.Fatal("expected error for nil request")
			}
			if product != nil {
				t.Errorf("expected nil product, got %+v", product)
			}
			if requested {
				t.Error("nil request reached the transport")
			}
		})
	}
}

func TestProductService_Delete(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("expected DELETE, got %s", r.Method)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	c := newTestClient("key", WithBaseURL(ts.URL))
	err := c.Products.Delete(context.Background(), 10)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
