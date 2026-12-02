package openrouter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGenerateMARC_ResponsesPrimary(t *testing.T) {
	var responsesHits atomic.Int32
	var completionsHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/responses":
			responsesHits.Add(1)
			var reqPayload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&reqPayload); err != nil {
				t.Fatalf("decode request body: %v", err)
			}
			instr, _ := reqPayload["instructions"].(string)
			if !strings.Contains(strings.ToLower(instr), "signature") {
				t.Fatalf("expected instructions to forbid trailing name/signature, got %q", instr)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"output": [
					{
						"type": "function_call",
						"call_id": "call_1",
						"name": "generate_marc",
						"arguments": "{\"name\":\"Billing Inquiry\",\"keywords\":[\"invoice\",\"receipt\"],\"match_mode\":\"any\",\"auto_reply_message\":\"Thanks for reaching out about billing.\"}"
					}
				]
			}`))
		case "/chat/completions":
			completionsHits.Add(1)
			http.Error(w, "should not be called", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient("test-key")
	client.BaseURL = srv.URL
	client.RetryBaseDelay = 5 * time.Millisecond

	got, err := client.GenerateMARC(context.Background(), "openai/gpt-4o-mini", "Reply to invoice questions")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Name != "Billing Inquiry" {
		t.Fatalf("expected name Billing Inquiry, got %q", got.Name)
	}
	if got.CooldownHours != 168 || got.ReplySubjectPrefix != "RE: " {
		t.Fatalf("expected defaults populated, got cooldown=%d prefix=%q", got.CooldownHours, got.ReplySubjectPrefix)
	}
	if responsesHits.Load() != 1 || completionsHits.Load() != 0 {
		t.Fatalf("expected 1 responses hit and 0 completions hits, got responses=%d completions=%d", responsesHits.Load(), completionsHits.Load())
	}
}

func TestGenerateMARC_FallbackToCompletionsOn429(t *testing.T) {
	var responsesHits atomic.Int32
	var completionsHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/responses":
			responsesHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"message":"Rate limit exceeded on responses endpoint"}}`))
		case "/chat/completions":
			completionsHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"choices": [{
					"message": {
						"tool_calls": [{
							"function": {
								"name": "generate_marc",
								"arguments": "{\"name\":\"Support OOO\",\"keywords\":[\"urgent\",\"help\"],\"match_mode\":\"any\",\"auto_reply_message\":\"We received your ticket.\"}"
							}
						}]
					}
				}]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient("test-key")
	client.BaseURL = srv.URL
	client.MaxRetries = 1
	client.RetryBaseDelay = 5 * time.Millisecond

	got, err := client.GenerateMARC(context.Background(), "google/gemini-2.5-flash", "Auto reply for urgent tickets")
	if err != nil {
		t.Fatalf("expected completions fallback to succeed, got err: %v", err)
	}
	if got.Name != "Support OOO" {
		t.Fatalf("expected Support OOO, got %q", got.Name)
	}
	if responsesHits.Load() != 2 {
		t.Fatalf("expected 2 responses attempts (1 retry), got %d", responsesHits.Load())
	}
	if completionsHits.Load() != 1 {
		t.Fatalf("expected 1 completions fallback call, got %d", completionsHits.Load())
	}
}

func TestGenerateMARC_RetriesTransient429OnResponses(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"temporarily rate-limited"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"output_text": "{\"name\":\"Press Kit\",\"keywords\":[\"press\",\"media\"],\"match_mode\":\"any\",\"auto_reply_message\":\"Press inquiries go to press@example.com\"}"
		}`))
	}))
	defer srv.Close()

	client := NewClient("test-key")
	client.BaseURL = srv.URL
	client.MaxRetries = 2
	client.RetryBaseDelay = 5 * time.Millisecond

	got, err := client.GenerateMARC(context.Background(), "anthropic/claude-3.5-sonnet", "Handle press inquiries")
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if got.Name != "Press Kit" {
		t.Fatalf("expected Press Kit, got %q", got.Name)
	}
	if got.MatchMode != "any" && got.MatchMode != "all" {
		t.Fatalf("expected valid match mode, got %q", got.MatchMode)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts.Load())
	}
}

func TestGenerateMARC_BothEndpoints429SurfacesDetails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"code":    429,
				"message": "Upstream provider quota exhausted for " + r.URL.Path,
			},
		})
	}))
	defer srv.Close()

	client := NewClient("test-key")
	client.BaseURL = srv.URL
	client.MaxRetries = -1 // no retries
	client.RetryBaseDelay = 5 * time.Millisecond

	_, err := client.GenerateMARC(context.Background(), "meta-llama/llama-3.3-70b-instruct:free", "Test strategy")
	if err == nil {
		t.Fatal("expected error when both endpoints return 429")
	}
	msg := err.Error()
	if !strings.Contains(msg, "status 429") || !strings.Contains(msg, "Upstream provider quota exhausted") {
		t.Fatalf("expected detailed 429 error, got: %s", msg)
	}
}

func TestGenerateMassEmail_ResponsesAndFallback(t *testing.T) {
	var responsesHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/responses":
			responsesHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"output": [{
					"type": "function_call",
					"call_id": "call_mass_1",
					"name": "generate_mass_email",
					"arguments": "{\"subject_template\":\"Hello {{first_name}} from {{company}}\",\"body_template\":\"Hi {{first_name}}, wanted to reach out regarding {{company}}.\"}"
				}]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient("test-key")
	client.BaseURL = srv.URL
	client.RetryBaseDelay = 5 * time.Millisecond

	got, err := client.GenerateMassEmail(
		context.Background(),
		"openai/gpt-4o-mini",
		"Invite leads to a demo",
		[]string{"first_name", "company"},
		map[string]string{"first_name": "Alice", "company": "Acme"},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(got.SubjectTemplate, "{{first_name}}") || !strings.Contains(got.BodyTemplate, "{{company}}") {
		t.Fatalf("expected column placeholders in templates, got subject=%q body=%q", got.SubjectTemplate, got.BodyTemplate)
	}
	if responsesHits.Load() != 1 {
		t.Fatalf("expected 1 responses hit, got %d", responsesHits.Load())
	}
}
