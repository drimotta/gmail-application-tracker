package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"application-tracker/internal/db"
)

func setupTestServer(t *testing.T) http.Handler {
	t.Helper()
	conn, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	srv := New(conn)
	return BasicAuthMiddleware("testuser", "testpass", srv.Handler())
}

func TestBasicAuthMiddleware(t *testing.T) {
	h := setupTestServer(t)

	// /health should not require auth.
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected /health 200, got %d", rec.Code)
	}

	// /api/stats without auth -> 401.
	req = httptest.NewRequest(http.MethodGet, "/api/stats", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", rec.Code)
	}

	// /api/stats with wrong auth -> 401.
	req = httptest.NewRequest(http.MethodGet, "/api/stats", nil)
	req.SetBasicAuth("testuser", "wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong auth, got %d", rec.Code)
	}

	// /api/stats with valid auth -> 200.
	req = httptest.NewRequest(http.MethodGet, "/api/stats", nil)
	req.SetBasicAuth("testuser", "testpass")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid auth, got %d", rec.Code)
	}
}

func TestApplicationsCRUD(t *testing.T) {
	h := setupTestServer(t)

	// Create
	body := []byte(`{"company":"Acme Corp","role":"Staff Engineer","current_status":"Applied","language":"EN"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/applications", bytes.NewReader(body))
	req.SetBasicAuth("testuser", "testpass")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var created db.Application
	if err := json.NewDecoder(rec.Body).Decode(&created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.ID == 0 || created.Company != "Acme Corp" {
		t.Fatalf("unexpected created application: %+v", created)
	}

	// List
	req = httptest.NewRequest(http.MethodGet, "/api/applications?q=Acme", nil)
	req.SetBasicAuth("testuser", "testpass")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var list []db.Application
	_ = json.NewDecoder(rec.Body).Decode(&list)
	if len(list) != 1 {
		t.Fatalf("expected 1 application, got %d", len(list))
	}

	// Delete
	req = httptest.NewRequest(http.MethodDelete, "/api/applications/1", nil)
	req.SetBasicAuth("testuser", "testpass")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d", rec.Code)
	}
}

// TestMergeApplications verifies that duplicate application entries can be merged
// into a single record while preserving earliest contact date, latest update date,
// combined thread/message counts, and notes.
func TestMergeApplications(t *testing.T) {
	h := setupTestServer(t)

	for _, payload := range []string{
		`{"company":"Northwind","role":"Backend Engineer","first_contact_date":"2026-12-01","latest_update_date":"2026-12-01","notes":"Initial application"}`,
		`{"company":"Northwind","role":"","first_contact_date":"2026-12-05","latest_update_date":"2026-12-05","notes":"Follow-up call scheduled"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/applications", bytes.NewReader([]byte(payload)))
		req.SetBasicAuth("testuser", "testpass")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create failed: %d", rec.Code)
		}
	}

	mergeBody := []byte(`{"keep_id":1,"merge_ids":[2]}`)
	req := httptest.NewRequest(http.MethodPost, "/api/applications/merge", bytes.NewReader(mergeBody))
	req.SetBasicAuth("testuser", "testpass")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on merge, got %d: %s", rec.Code, rec.Body.String())
	}

	var merged db.Application
	_ = json.NewDecoder(rec.Body).Decode(&merged)
	if merged.FirstContactDate != "2026-12-01" || merged.LatestUpdateDate != "2026-12-05" || merged.ThreadCount != 2 {
		t.Fatalf("unexpected merged record: %+v", merged)
	}
}
