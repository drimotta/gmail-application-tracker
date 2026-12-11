package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonHTTPResponse(body any) *http.Response {
	b, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(b)),
	}
}

// sampleDecisions returns two representative thread reconciliation decisions
// used across provider adapter tests.
func sampleDecisions() []ThreadDecision {
	return []ThreadDecision{
		{
			ThreadKey:            "thread-f:999001",
			MatchedApplicationID: 42,
			Company:              "Northwind Systems",
			Role:                 "Platform Engineer",
			CurrentStatus:        "Rejected",
			ChannelOrATS:         "Direct / Company ATS",
			Language:             "EN",
			Notes:                "Application not moving forward",
		},
		{
			ThreadKey:            "thread-f:999002",
			MatchedApplicationID: 0,
			Company:              "ACME",
			Role:                 "Software Engineer",
			CurrentStatus:        "Applied",
			ChannelOrATS:         "Direct Email",
			Language:             "DE",
			Notes:                "Outbound application sent to jobs@acme.io",
		},
	}
}

// TestOpenAICompatibleReconciler verifies that any OpenAI-compatible endpoint
// (OpenAI, Ollama, OpenRouter, Groq, vLLM, Mistral, DeepSeek) works behind the
// vendor-independent Reconciler interface.
func TestOpenAICompatibleReconciler(t *testing.T) {
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/v1/chat/completions" {
				t.Errorf("expected /v1/chat/completions, got %s", r.URL.Path)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
				t.Errorf("expected Bearer sk-test, got %q", got)
			}
			raw, _ := json.Marshal(sampleDecisions())
			wrapped := "```json\n" + string(raw) + "\n```"
			return jsonHTTPResponse(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]any{"content": wrapped}},
				},
			}), nil
		}),
	}

	rec, err := NewReconciler(Config{
		Provider:        "openai",
		BaseURL:         "http://llm.local/v1",
		APIKey:          "sk-test",
		Model:           "qwen2.5:14b",
		CandidateName:   "Jane Doe",
		CandidateEmails: []string{"jane@example.com"},
		HTTPClient:      client,
	})
	if err != nil {
		t.Fatalf("NewReconciler failed: %v", err)
	}
	assertReconcilerOutput(t, rec)
}

// TestAnthropicReconciler verifies native Anthropic /messages compatibility.
func TestAnthropicReconciler(t *testing.T) {
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/v1/messages" {
				t.Errorf("expected /v1/messages, got %s", r.URL.Path)
			}
			if got := r.Header.Get("x-api-key"); got != "ant-key" {
				t.Errorf("expected x-api-key ant-key, got %q", got)
			}
			raw, _ := json.Marshal(sampleDecisions())
			return jsonHTTPResponse(map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": string(raw)},
				},
			}), nil
		}),
	}

	rec, err := NewReconciler(Config{
		Provider:   "anthropic",
		APIKey:     "ant-key",
		Model:      "claude-3-5-haiku-latest",
		HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("NewReconciler failed: %v", err)
	}
	assertReconcilerOutput(t, rec)
}

// TestGeminiNativeReconciler verifies native Google generateContent compatibility.
func TestGeminiNativeReconciler(t *testing.T) {
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if got := r.Header.Get("x-goog-api-key"); got != "gem-key" {
				t.Errorf("expected x-goog-api-key gem-key, got %q", got)
			}
			raw, _ := json.Marshal(sampleDecisions())
			return jsonHTTPResponse(map[string]any{
				"candidates": []map[string]any{
					{
						"content": map[string]any{
							"parts": []map[string]any{{"text": string(raw)}},
						},
					},
				},
			}), nil
		}),
	}

	rec, err := NewReconciler(Config{
		Provider:   "gemini",
		APIKey:     "gem-key",
		Model:      "gemini-2.5-flash",
		HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("NewReconciler failed: %v", err)
	}
	assertReconcilerOutput(t, rec)
}

func assertReconcilerOutput(t *testing.T, rec Reconciler) {
	t.Helper()
	existing := []ExistingAppSummary{
		{
			ID:            42,
			Company:       "Northwind Systems",
			Role:          "Platform Engineer",
			CurrentStatus: "Applied",
			ContactEmail:  "hiring@northwind.example.com",
			LatestSubject: "Northwind Systems | We received your application!",
		},
	}
	candidates := []CandidateThread{
		{
			ThreadKey:    "thread-f:999001",
			From:         "Northwind Hiring <hiring@northwind.example.com>",
			To:           "jane@example.com",
			Subject:      "Northwind Systems | Your Application",
			Snippet:      "Unfortunately we are not moving forward.",
			FirstDate:    "2026-12-11",
			LastDate:     "2026-12-11",
			MessageCount: 1,
		},
		{
			ThreadKey:    "thread-f:999002",
			From:         "Jane Doe <jane@example.com>",
			To:           "jobs@acme.io",
			Subject:      "Backend Engineer Application",
			Snippet:      "Hello ACME team, attached is my resume...",
			FirstDate:    "2026-12-09",
			LastDate:     "2026-12-09",
			MessageCount: 1,
		},
	}

	got, err := rec.ReconcileThreads(context.Background(), existing, candidates)
	if err != nil {
		t.Fatalf("ReconcileThreads failed: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 decisions, got %d", len(got))
	}
	if got["thread-f:999001"].MatchedApplicationID != 42 || got["thread-f:999001"].CurrentStatus != "Rejected" {
		t.Fatalf("unexpected decision for 999001: %+v", got["thread-f:999001"])
	}
	if got["thread-f:999002"].MatchedApplicationID != 0 || got["thread-f:999002"].Company != "ACME" {
		t.Fatalf("unexpected decision for 999002: %+v", got["thread-f:999002"])
	}
}

// TestVertexExpressGeminiReconciler verifies that Vertex AI Express Mode API keys
// (prefixed with "AQ.") automatically route to aiplatform.googleapis.com/v1/publishers/google.
func TestVertexExpressGeminiReconciler(t *testing.T) {
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "aiplatform.googleapis.com" {
				t.Errorf("expected host aiplatform.googleapis.com for AQ. key, got %s", r.URL.Host)
			}
			wantPath := "/v1/publishers/google/models/gemini-2.5-flash:generateContent"
			if r.URL.Path != wantPath {
				t.Errorf("expected path %s, got %s", wantPath, r.URL.Path)
			}
			if got := r.Header.Get("x-goog-api-key"); got != "AQ.test-vertex-express-key" {
				t.Errorf("expected x-goog-api-key AQ.test-vertex-express-key, got %q", got)
			}
			raw, _ := json.Marshal(sampleDecisions())
			return jsonHTTPResponse(map[string]any{
				"candidates": []map[string]any{
					{
						"content": map[string]any{
							"parts": []map[string]any{{"text": string(raw)}},
						},
					},
				},
			}), nil
		}),
	}

	rec, err := NewReconciler(Config{
		Provider:   "gemini",
		APIKey:     "AQ.test-vertex-express-key",
		Model:      "gemini-2.5-flash",
		HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("NewReconciler failed: %v", err)
	}
	assertReconcilerOutput(t, rec)
}

// TestParseDecisionsJSON_ArbitraryWrapperObject ensures that models returning an object
// with a custom top-level key (e.g. {"results": [...]}) instead of a bare array still parse cleanly.
func TestParseDecisionsJSON_ArbitraryWrapperObject(t *testing.T) {
	raw := `{"results":[{"thread_key":"thread-f:1","matched_application_id":7,"company":"Northwind","current_status":"Applied"}]}`
	got, err := parseDecisionsJSON(raw)
	if err != nil {
		t.Fatalf("parseDecisionsJSON failed: %v", err)
	}
	if len(got) != 1 || got[0].MatchedApplicationID != 7 {
		t.Fatalf("unexpected parsed decisions: %+v", got)
	}
}
