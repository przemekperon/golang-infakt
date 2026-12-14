package infakt

import (
	"net/url"
	"testing"
)

func TestAddOptions_ClampsLimit(t *testing.T) {
	got, err := addOptions("/v3/x.json", &ListOptions{Limit: 250})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if u.Query().Get("limit") != "100" {
		t.Errorf("expected limit clamped to 100, got %q", u.Query().Get("limit"))
	}
}

func TestAddOptions_OrderFieldsFilters(t *testing.T) {
	got, err := addOptions("/v3/x.json", &ListOptions{
		Order:   "name asc",
		Fields:  []string{"id", "name", "services(name,tax_symbol)"},
		Filters: map[string]string{"number_eq": "1/2026"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	q := u.Query()
	if q.Get("order") != "name asc" {
		t.Errorf("expected order, got %q", q.Get("order"))
	}
	if q.Get("fields") != "id,name,services(name,tax_symbol)" {
		t.Errorf("expected fields joined, got %q", q.Get("fields"))
	}
	if q.Get("q[number_eq]") != "1/2026" {
		t.Errorf("expected q[number_eq] filter, got %q", q.Get("q[number_eq]"))
	}
}

func TestAddOptions_Nil(t *testing.T) {
	got, err := addOptions("/v3/x.json", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "/v3/x.json" {
		t.Errorf("expected unchanged path, got %q", got)
	}
}

func TestAddOptions_OffsetWithLimit(t *testing.T) {
	tests := []struct {
		name            string
		base            string
		opts            *ListOptions
		wantOffset      string
		wantOffsetParam bool
		wantLimit       string
	}{
		{
			name:            "limit explicitly includes offset zero",
			base:            "/v3/x.json",
			opts:            &ListOptions{Limit: 1},
			wantOffset:      "0",
			wantOffsetParam: true,
			wantLimit:       "1",
		},
		{
			name:            "positive offset works as before",
			base:            "/v3/x.json",
			opts:            &ListOptions{Offset: 10, Limit: 5},
			wantOffset:      "10",
			wantOffsetParam: true,
			wantLimit:       "5",
		},
		{
			name:            "existing base offset is preserved",
			base:            "/v3/x.json?offset=7&foo=bar",
			opts:            &ListOptions{Limit: 3},
			wantOffset:      "7",
			wantOffsetParam: true,
			wantLimit:       "3",
		},
		{
			name:            "explicit zero does not overwrite existing base offset",
			base:            "/v3/x.json?offset=7",
			opts:            &ListOptions{Offset: 0, Limit: 3},
			wantOffset:      "7",
			wantOffsetParam: true,
			wantLimit:       "3",
		},
		{
			name:            "positive offset overrides base offset",
			base:            "/v3/x.json?offset=7",
			opts:            &ListOptions{Offset: 2, Limit: 3},
			wantOffset:      "2",
			wantOffsetParam: true,
			wantLimit:       "3",
		},
		{
			name:            "negative offset remains ignored",
			base:            "/v3/x.json",
			opts:            &ListOptions{Offset: -2, Limit: 3},
			wantOffsetParam: false,
			wantLimit:       "3",
		},
		{
			name:            "zero options unchanged",
			base:            "/v3/x.json",
			opts:            &ListOptions{},
			wantOffsetParam: false,
		},
		{
			name:            "offset without limit works as before",
			base:            "/v3/x.json",
			opts:            &ListOptions{Offset: 4},
			wantOffset:      "4",
			wantOffsetParam: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := addOptions(tt.base, tt.opts)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			u, err := url.Parse(got)
			if err != nil {
				t.Fatalf("unexpected parse error: %v", err)
			}
			q := u.Query()
			if q.Has("offset") != tt.wantOffsetParam {
				t.Errorf("offset presence = %v, want %v (url %q)", q.Has("offset"), tt.wantOffsetParam, got)
			}
			if tt.wantOffsetParam && q.Get("offset") != tt.wantOffset {
				t.Errorf("offset = %q, want %q", q.Get("offset"), tt.wantOffset)
			}
			if q.Get("limit") != tt.wantLimit {
				t.Errorf("limit = %q, want %q", q.Get("limit"), tt.wantLimit)
			}
		})
	}
}
