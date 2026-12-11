// Package llm provides a vendor-independent interface for post-sync job application
// deduplication and classification across email threads. It supports any OpenAI-compatible
// endpoint (OpenAI, Ollama, llama.cpp, vLLM, OpenRouter, Groq, Mistral, DeepSeek),
// Anthropic's Messages API, and Google's Gemini API using only the Go standard library.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Config defines provider-agnostic settings for connecting to an LLM backend.
type Config struct {
	Provider        string       // "openai" (default; covers Ollama/OpenRouter/Groq/vLLM/OpenAI), "anthropic", or "gemini"
	BaseURL         string       // Optional custom base URL (e.g. "http://127.0.0.1:11434/v1" for local Ollama)
	APIKey          string       // Optional for local self-hosted endpoints (Ollama/vLLM), required for hosted APIs
	Model           string       // Model identifier (e.g. "qwen2.5:14b", "gpt-4o-mini", "claude-3-5-haiku-latest", "gemini-2.5-flash")
	CandidateName   string       // Optional candidate display name excluded from company extraction
	CandidateEmails []string     // Optional candidate email addresses excluded from company extraction
	HTTPClient      *http.Client // Optional custom HTTP client (used for testing or custom timeouts)
}

// ExistingAppSummary is a compact representation of an active job application passed
// as reference context so the LLM can match follow-up/rejection threads to existing rows.
type ExistingAppSummary struct {
	ID            int64  `json:"id"`
	Company       string `json:"company"`
	Role          string `json:"role"`
	CurrentStatus string `json:"current_status"`
	ChannelOrATS  string `json:"channel_or_ats,omitempty"`
	ContactEmail  string `json:"contact_email,omitempty"`
	LatestSubject string `json:"latest_subject,omitempty"`
}

// CandidateThread represents a synced email thread requiring classification and
// cross-thread deduplication against existing applications.
type CandidateThread struct {
	ThreadKey    string `json:"thread_key"`
	From         string `json:"from"`
	To           string `json:"to"`
	Subject      string `json:"subject"`
	Snippet      string `json:"snippet"`
	FirstDate    string `json:"first_date"`
	LastDate     string `json:"last_date"`
	MessageCount int    `json:"message_count"`
}

// ThreadDecision is the structured classification and merge target returned by the LLM
// for a single CandidateThread.
type ThreadDecision struct {
	ThreadKey            string `json:"thread_key"`
	MatchedApplicationID int64  `json:"matched_application_id"` // 0 if brand-new application; >0 to merge/update existing ID
	Company              string `json:"company"`
	Role                 string `json:"role"`
	CurrentStatus        string `json:"current_status"`
	ChannelOrATS         string `json:"channel_or_ats"`
	Language             string `json:"language"`
	Notes                string `json:"notes"`
}

// Reconciler abstracts vendor-specific HTTP transport for thread reconciliation.
type Reconciler interface {
	ProviderName() string
	ReconcileThreads(ctx context.Context, existing []ExistingAppSummary, candidates []CandidateThread) (map[string]ThreadDecision, error)
}

// ConfigFromEnv reads vendor-independent LLM_* and USER_* environment variables.
// Returns false if neither LLM_API_KEY nor LLM_BASE_URL is configured.
func ConfigFromEnv() (Config, bool) {
	var userEmails []string
	for _, part := range strings.Split(os.Getenv("USER_EMAILS"), ",") {
		if e := strings.TrimSpace(part); e != "" {
			userEmails = append(userEmails, e)
		}
	}

	baseURL := strings.TrimSpace(os.Getenv("LLM_BASE_URL"))
	if baseURL != "" && !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		baseURL = ""
	}

	cfg := Config{
		Provider:        strings.ToLower(strings.TrimSpace(os.Getenv("LLM_PROVIDER"))),
		BaseURL:         baseURL,
		APIKey:          strings.TrimSpace(os.Getenv("LLM_API_KEY")),
		Model:           strings.TrimSpace(os.Getenv("LLM_MODEL")),
		CandidateName:   strings.TrimSpace(os.Getenv("USER_NAME")),
		CandidateEmails: userEmails,
	}
	if cfg.APIKey == "" && cfg.BaseURL == "" {
		return cfg, false
	}
	if cfg.Provider == "" {
		switch {
		case strings.Contains(cfg.BaseURL, "anthropic.com") || strings.HasPrefix(cfg.APIKey, "sk-ant-"):
			cfg.Provider = "anthropic"
		case (strings.Contains(cfg.BaseURL, "googleapis.com") && !strings.Contains(cfg.BaseURL, "/openai")) ||
			strings.HasPrefix(cfg.APIKey, "AIza") || strings.HasPrefix(cfg.APIKey, "AQ."):
			cfg.Provider = "gemini"
		default:
			cfg.Provider = "openai"
		}
	}
	return cfg, true
}

// NewReconciler constructs a vendor-independent Reconciler for the given Config.
func NewReconciler(cfg Config) (Reconciler, error) {
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if provider == "" {
		provider = "openai"
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 90 * time.Second}
	}

	switch provider {
	case "openai", "openai-compatible", "ollama", "openrouter":
		base := strings.TrimRight(cfg.BaseURL, "/")
		if base == "" {
			base = "https://api.openai.com/v1"
		}
		model := cfg.Model
		if model == "" {
			model = "gpt-4o-mini"
		}
		return &httpReconciler{
			provider:        "openai-compatible",
			baseURL:         base,
			apiKey:          cfg.APIKey,
			model:           model,
			candidateName:   cfg.CandidateName,
			candidateEmails: cfg.CandidateEmails,
			client:          httpClient,
			callFn:          callOpenAICompatible,
		}, nil

	case "anthropic":
		base := strings.TrimRight(cfg.BaseURL, "/")
		if base == "" {
			base = "https://api.anthropic.com/v1"
		}
		model := cfg.Model
		if model == "" {
			model = "claude-3-5-haiku-latest"
		}
		return &httpReconciler{
			provider:        "anthropic",
			baseURL:         base,
			apiKey:          cfg.APIKey,
			model:           model,
			candidateName:   cfg.CandidateName,
			candidateEmails: cfg.CandidateEmails,
			client:          httpClient,
			callFn:          callAnthropic,
		}, nil

	case "gemini", "google", "vertex":
		base := strings.TrimRight(cfg.BaseURL, "/")
		if base == "" {
			// Google Cloud Vertex AI Express Mode keys start with "AQ." and must target
			// aiplatform.googleapis.com, whereas Google AI Studio keys ("AIza...") target
			// generativelanguage.googleapis.com.
			if provider == "vertex" || strings.HasPrefix(cfg.APIKey, "AQ.") {
				base = "https://aiplatform.googleapis.com/v1/publishers/google"
			} else {
				base = "https://generativelanguage.googleapis.com/v1beta"
			}
		}
		model := cfg.Model
		if model == "" {
			model = "gemini-2.5-flash"
		}
		return &httpReconciler{
			provider:        "gemini",
			baseURL:         base,
			apiKey:          cfg.APIKey,
			model:           model,
			candidateName:   cfg.CandidateName,
			candidateEmails: cfg.CandidateEmails,
			client:          httpClient,
			callFn:          callGeminiNative,
		}, nil

	default:
		return nil, fmt.Errorf("unsupported LLM_PROVIDER %q (use openai, anthropic, or gemini)", cfg.Provider)
	}
}

type transportFn func(ctx context.Context, r *httpReconciler, systemPrompt, userPrompt string) (string, error)

type httpReconciler struct {
	provider        string
	baseURL         string
	apiKey          string
	model           string
	candidateName   string
	candidateEmails []string
	client          *http.Client
	callFn          transportFn
}

func (r *httpReconciler) ProviderName() string {
	return r.provider + ":" + r.model
}

func (r *httpReconciler) ReconcileThreads(ctx context.Context, existing []ExistingAppSummary, candidates []CandidateThread) (map[string]ThreadDecision, error) {
	if len(candidates) == 0 {
		return map[string]ThreadDecision{}, nil
	}

	sysPrompt, userPrompt, err := buildPrompts(r.candidateName, r.candidateEmails, existing, candidates)
	if err != nil {
		return nil, err
	}

	rawText, err := r.callFn(ctx, r, sysPrompt, userPrompt)
	if err != nil {
		return nil, err
	}

	decisions, err := parseDecisionsJSON(rawText)
	if err != nil {
		return nil, fmt.Errorf("parse LLM JSON output: %w", err)
	}

	byKey := make(map[string]ThreadDecision, len(decisions))
	for _, d := range decisions {
		if d.ThreadKey != "" {
			byKey[d.ThreadKey] = d
		}
	}
	return byKey, nil
}

func buildPrompts(candidateName string, candidateEmails []string, existing []ExistingAppSummary, candidates []CandidateThread) (string, string, error) {
	who := "the candidate"
	if candidateName != "" {
		who = "candidate " + candidateName
	}
	if len(candidateEmails) > 0 {
		who += " (emails: " + strings.Join(candidateEmails, ", ") + ")"
	}

	sys := fmt.Sprintf(`You are a job-application deduplication and extraction engine for %s.
Rules:
1. NEVER output the candidate's own name or email domain as the company. If an email was sent BY the candidate, inspect the "to" address, subject, and snippet to identify the target company.
2. NEVER output an ATS platform (Ashby, Greenhouse, LinkedIn, Personio, Lever, Workable, Teamtailor, Wellfound, JOIN, Coderbyte) as the company when the actual hiring company is mentioned in the subject, snippet, or existing applications.
3. Compare each candidate thread against existing_applications. Match ignoring legal entity suffixes ("GmbH", "Inc.", "B.V.", "Labs", "Hiring Team"). In particular, if an existing application is in "Draft / Sign-in Link" or "Applied" status and a confirmation, follow-up, interview invite, coding assessment, or rejection arrives for that same company on a new thread, you MUST set matched_application_id to that existing application's id! Otherwise set matched_application_id to 0.
4. Set current_status to one of: "Applied", "Applied / Replied", "Recruiter Outreach", "Interviewing", "Assessment", "Offer", "Rejected", "Withdrawn".
5. Set language to a 2-letter ISO code such as "EN", "DE", "PT", or "ES".
6. Return ONLY a valid JSON array of objects with keys: thread_key, matched_application_id, company, role, current_status, channel_or_ats, language, notes.`, who)

	payload := struct {
		ExistingApplications []ExistingAppSummary `json:"existing_applications"`
		CandidateThreads     []CandidateThread    `json:"candidate_threads"`
	}{
		ExistingApplications: existing,
		CandidateThreads:     candidates,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", "", err
	}
	return sys, string(b), nil
}

func callOpenAICompatible(ctx context.Context, r *httpReconciler, sysPrompt, userPrompt string) (string, error) {
	reqBody := map[string]any{
		"model":       r.model,
		"temperature": 0,
		"messages": []map[string]string{
			{"role": "system", "content": sysPrompt},
			{"role": "user", "content": userPrompt},
		},
	}
	b, _ := json.Marshal(reqBody)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.baseURL+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.apiKey)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("openai-compatible HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Choices) == 0 {
		return "", errors.New("empty choices in openai-compatible response")
	}
	return parsed.Choices[0].Message.Content, nil
}

func callAnthropic(ctx context.Context, r *httpReconciler, sysPrompt, userPrompt string) (string, error) {
	reqBody := map[string]any{
		"model":       r.model,
		"max_tokens":  4096,
		"temperature": 0,
		"system":      sysPrompt,
		"messages": []map[string]string{
			{"role": "user", "content": userPrompt},
		},
	}
	b, _ := json.Marshal(reqBody)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.baseURL+"/messages", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	if r.apiKey != "" {
		req.Header.Set("x-api-key", r.apiKey)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("anthropic HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
	}

	var parsed struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Content) == 0 {
		return "", errors.New("empty content in anthropic response")
	}
	return parsed.Content[0].Text, nil
}

func callGeminiNative(ctx context.Context, r *httpReconciler, sysPrompt, userPrompt string) (string, error) {
	reqBody := map[string]any{
		"systemInstruction": map[string]any{
			"parts": []map[string]string{{"text": sysPrompt}},
		},
		"contents": []map[string]any{
			{
				"role":  "user",
				"parts": []map[string]string{{"text": userPrompt}},
			},
		},
		"generationConfig": map[string]any{
			"temperature":      0,
			"responseMimeType": "application/json",
			"responseSchema": map[string]any{
				"type": "ARRAY",
				"items": map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"thread_key":             map[string]any{"type": "STRING"},
						"matched_application_id": map[string]any{"type": "INTEGER"},
						"company":                map[string]any{"type": "STRING"},
						"role":                   map[string]any{"type": "STRING"},
						"current_status":         map[string]any{"type": "STRING"},
						"channel_or_ats":         map[string]any{"type": "STRING"},
						"language":               map[string]any{"type": "STRING"},
						"notes":                  map[string]any{"type": "STRING"},
					},
					"required": []string{
						"thread_key", "matched_application_id", "company",
						"role", "current_status", "channel_or_ats", "language", "notes",
					},
				},
			},
		},
	}
	b, _ := json.Marshal(reqBody)

	modelName := strings.TrimPrefix(r.model, "models/")
	endpoint := fmt.Sprintf("%s/models/%s:generateContent", r.baseURL, modelName)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.apiKey != "" {
		req.Header.Set("x-goog-api-key", r.apiKey)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("gemini HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
	}

	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content.Parts) == 0 {
		return "", errors.New("empty candidates in gemini response")
	}
	return parsed.Candidates[0].Content.Parts[0].Text, nil
}

// parseDecisionsJSON strips optional markdown code fences (common in local/open-weights
// models) and unmarshals either a JSON array or a wrapper object containing a "decisions" array.
func parseDecisionsJSON(raw string) ([]ThreadDecision, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.Index(s, "\n"); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}

	var arr []ThreadDecision
	if err := json.Unmarshal([]byte(s), &arr); err == nil {
		return arr, nil
	}

	// Handle any wrapper object (e.g. {"decisions": [...]}, {"results": [...]}, {"threads": [...]}).
	var objMap map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &objMap); err == nil {
		for _, val := range objMap {
			var inner []ThreadDecision
			if err := json.Unmarshal(val, &inner); err == nil && inner != nil {
				return inner, nil
			}
		}
	}

	return nil, fmt.Errorf("expected JSON array of decisions, got: %s", truncate(s, 200))
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
