package openrouter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const defaultBaseURL = "https://openrouter.ai/api/v1"

type Model struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	ContextLength int    `json:"context_length"`
	Pricing       struct {
		Prompt     string `json:"prompt"`
		Completion string `json:"completion"`
	} `json:"pricing"`
}

type GeneratedMARC struct {
	Name               string   `json:"name"`
	Keywords           []string `json:"keywords"`
	ExcludeKeywords    []string `json:"exclude_keywords"`
	MatchMode          string   `json:"match_mode"`
	ReplySubjectPrefix string   `json:"reply_subject_prefix"`
	AutoReplyMessage   string   `json:"auto_reply_message"`
	CooldownHours      int      `json:"cooldown_hours"`
}

type GeneratedMassTemplate struct {
	SubjectTemplate string `json:"subject_template"`
	BodyTemplate    string `json:"body_template"`
}

type Client struct {
	APIKey     string
	BaseURL    string
	HTTPClient *http.Client

	// MaxRetries controls retry attempts on transient 429/5xx HTTP errors.
	// When zero, a sensible default (2 retries = 3 total attempts per endpoint) is used.
	MaxRetries int
	// RetryBaseDelay controls initial backoff between retries (default 1s).
	RetryBaseDelay time.Duration
}

type apiError struct {
	StatusCode int
	Message    string
	RetryAfter time.Duration
}

func (e *apiError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("status %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("status %d", e.StatusCode)
}

func NewClient(apiKey string) *Client {
	return &Client{
		APIKey:         apiKey,
		BaseURL:        defaultBaseURL,
		HTTPClient:     &http.Client{Timeout: 60 * time.Second},
		MaxRetries:     2,
		RetryBaseDelay: time.Second,
	}
}

func (c *Client) baseURL() string {
	b := strings.TrimSpace(c.BaseURL)
	if b == "" {
		return defaultBaseURL
	}
	return strings.TrimRight(b, "/")
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 60 * time.Second}
}

func (c *Client) maxRetries() int {
	if c.MaxRetries < 0 {
		return 0
	}
	if c.MaxRetries == 0 {
		return 2
	}
	return c.MaxRetries
}

func (c *Client) retryBaseDelay() time.Duration {
	if c.RetryBaseDelay <= 0 {
		return time.Second
	}
	return c.RetryBaseDelay
}

func (c *Client) ListModels(ctx context.Context) ([]Model, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL()+"/models", nil)
	if err != nil {
		return nil, err
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("openrouter models request failed: %s", extractOpenRouterError(resp.StatusCode, body))
	}
	var payload struct {
		Data []Model `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Data, nil
}

// GenerateMARC uses OpenRouter's Responses API first and automatically falls back
// to Chat Completions if the Responses endpoint fails (e.g. 429, unsupported model,
// or missing tool call). Both endpoints retry transient 429/5xx errors with backoff.
func (c *Client) GenerateMARC(ctx context.Context, modelID, strategyPrompt string) (*GeneratedMARC, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return nil, errors.New("openrouter API key is required")
	}

	out, respErr := c.generateViaResponses(ctx, modelID, strategyPrompt)
	if respErr == nil {
		return out, nil
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	out, compErr := c.generateViaCompletions(ctx, modelID, strategyPrompt)
	if compErr == nil {
		return out, nil
	}

	return nil, fmt.Errorf("responses API failed (%v); completions fallback failed (%w)", respErr, compErr)
}

const marcSystemInstruction = "You convert a user's email auto-reply strategy into a structured MARC configuration by calling the generate_marc tool. Always set match_mode to \"all\" by default so a message only triggers an auto-reply when ALL keywords are present (only use \"any\" if the user explicitly asks for OR/any matching). Always set reply_subject_prefix to \"RE: \" (uppercase RE: with a trailing space) unless the user specifies another subject prefix. Choose concise, distinguishing keywords (never generic filler words like 'email', 'hello', or 'message') so unrelated emails do not match. For auto_reply_message, write only the email body text: do NOT include any closing salutation, sign-off, sender name, placeholder (such as [Your Name]), or signature block at the bottom of the message."

func marcParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
			"keywords": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Specific distinguishing keywords that must appear in the email subject or body to trigger this auto-reply.",
			},
			"exclude_keywords": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"match_mode": map[string]any{
				"type":        "string",
				"enum":        []string{"all", "any"},
				"description": "Use \"all\" (default) so a reply is sent only when all keywords are present; use \"any\" only if explicitly requested.",
			},
			"reply_subject_prefix": map[string]any{
				"type":        "string",
				"description": "Reply subject prefix to prepend before the incoming email subject. Default to \"RE: \" unless the user specifies another prefix.",
			},
			"auto_reply_message": map[string]any{
				"type":        "string",
				"description": "Auto-reply email body only. Do NOT include any closing sign-off, sender name, placeholder name (e.g. [Your Name]), or signature at the bottom.",
			},
			"cooldown_hours": map[string]any{"type": "integer"},
		},
		"required": []string{"name", "keywords", "match_mode", "auto_reply_message"},
	}
}

func (c *Client) generateViaResponses(ctx context.Context, modelID, strategyPrompt string) (*GeneratedMARC, error) {
	reqBody := map[string]any{
		"model":        modelID,
		"instructions": marcSystemInstruction,
		"input":        strategyPrompt,
		"tools": []any{
			map[string]any{
				"type":        "function",
				"name":        "generate_marc",
				"description": "Generate a Mail Auto Reply Configuration (MARC) file with name, keywords, and auto-reply message.",
				"parameters":  marcParametersSchema(),
			},
		},
		"tool_choice": map[string]any{
			"type": "function",
			"name": "generate_marc",
		},
	}

	bodyBytes, err := c.postJSONWithRetry(ctx, c.baseURL()+"/responses", reqBody)
	if err != nil {
		return nil, err
	}

	var payload struct {
		OutputText string `json:"output_text"`
		Output     []struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			CallID    string `json:"call_id"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		return nil, fmt.Errorf("decode responses payload: %w", err)
	}

	for _, item := range payload.Output {
		if item.Type == "function_call" && strings.TrimSpace(item.Arguments) != "" {
			if out, err := parseGeneratedMARCJSON(item.Arguments); err == nil {
				return out, nil
			}
		}
	}

	if strings.TrimSpace(payload.OutputText) != "" {
		if out, err := parseGeneratedMARCJSON(payload.OutputText); err == nil {
			return out, nil
		}
	}

	for _, item := range payload.Output {
		for _, part := range item.Content {
			if strings.TrimSpace(part.Text) != "" {
				if out, err := parseGeneratedMARCJSON(part.Text); err == nil {
					return out, nil
				}
			}
		}
	}

	return nil, errors.New("responses model did not invoke generate_marc tool")
}

func (c *Client) generateViaCompletions(ctx context.Context, modelID, strategyPrompt string) (*GeneratedMARC, error) {
	toolSchema := map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        "generate_marc",
			"description": "Generate a Mail Auto Reply Configuration (MARC) file with name, keywords, and auto-reply message.",
			"parameters":  marcParametersSchema(),
		},
	}

	reqBody := map[string]any{
		"model": modelID,
		"messages": []map[string]string{
			{
				"role":    "system",
				"content": marcSystemInstruction,
			},
			{
				"role":    "user",
				"content": strategyPrompt,
			},
		},
		"tools":       []any{toolSchema},
		"tool_choice": map[string]any{"type": "function", "function": map[string]any{"name": "generate_marc"}},
	}

	bodyBytes, err := c.postJSONWithRetry(ctx, c.baseURL()+"/chat/completions", reqBody)
	if err != nil {
		return nil, err
	}

	var completion struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(bodyBytes, &completion); err != nil {
		return nil, fmt.Errorf("decode completions payload: %w", err)
	}
	if len(completion.Choices) == 0 {
		return nil, errors.New("model returned no choices")
	}

	for _, tc := range completion.Choices[0].Message.ToolCalls {
		if strings.TrimSpace(tc.Function.Arguments) != "" {
			if out, err := parseGeneratedMARCJSON(tc.Function.Arguments); err == nil {
				return out, nil
			}
		}
	}

	if strings.TrimSpace(completion.Choices[0].Message.Content) != "" {
		if out, err := parseGeneratedMARCJSON(completion.Choices[0].Message.Content); err == nil {
			return out, nil
		}
	}

	return nil, errors.New("model did not invoke generate_marc tool")
}

const massSystemInstruction = "You convert a user's mass email prompt and available CSV columns into a reusable email subject template and body template by calling the generate_mass_email tool. Use double-brace placeholders strictly from the provided available columns list (for example {{first_name}} or {{company}}). Never invent placeholder names that are not in the available columns list. Write natural, concise plain-text email copy. Do NOT add generic closing placeholders such as [Your Name] or signature blocks unless explicitly requested."

func massEmailParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"subject_template": map[string]any{
				"type":        "string",
				"description": "Email subject line template, optionally containing {{column}} placeholders from the provided CSV columns.",
			},
			"body_template": map[string]any{
				"type":        "string",
				"description": "Plain-text email body template using {{column}} placeholders strictly from the provided CSV columns. Do not add placeholder sign-offs like [Your Name].",
			},
		},
		"required": []string{"subject_template", "body_template"},
	}
}

func formatMassPromptInput(userPrompt string, selectedColumns []string, sampleRow map[string]string) string {
	var b strings.Builder
	b.WriteString("Available CSV columns (use {{column_name}} placeholders only from this list):\n")
	for _, col := range selectedColumns {
		if sample, ok := sampleRow[col]; ok && strings.TrimSpace(sample) != "" {
			b.WriteString(fmt.Sprintf("- {{%s}} (sample value: %q)\n", col, sample))
		} else {
			b.WriteString(fmt.Sprintf("- {{%s}}\n", col))
		}
	}
	b.WriteString("\nCampaign prompt:\n")
	b.WriteString(strings.TrimSpace(userPrompt))
	return b.String()
}

func (c *Client) GenerateMassEmail(ctx context.Context, modelID, userPrompt string, selectedColumns []string, sampleRow map[string]string) (*GeneratedMassTemplate, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return nil, errors.New("openrouter API key is required")
	}
	input := formatMassPromptInput(userPrompt, selectedColumns, sampleRow)

	out, respErr := c.generateMassViaResponses(ctx, modelID, input)
	if respErr == nil {
		return out, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	out, compErr := c.generateMassViaCompletions(ctx, modelID, input)
	if compErr == nil {
		return out, nil
	}
	return nil, fmt.Errorf("responses API failed (%v); completions fallback failed (%w)", respErr, compErr)
}

func (c *Client) generateMassViaResponses(ctx context.Context, modelID, userInput string) (*GeneratedMassTemplate, error) {
	reqBody := map[string]any{
		"model":        modelID,
		"instructions": massSystemInstruction,
		"input":        userInput,
		"tools": []any{
			map[string]any{
				"type":        "function",
				"name":        "generate_mass_email",
				"description": "Generate a subject template and templated body using selected CSV column placeholders.",
				"parameters":  massEmailParametersSchema(),
			},
		},
		"tool_choice": map[string]any{
			"type": "function",
			"name": "generate_mass_email",
		},
	}

	bodyBytes, err := c.postJSONWithRetry(ctx, c.baseURL()+"/responses", reqBody)
	if err != nil {
		return nil, err
	}

	var payload struct {
		OutputText string `json:"output_text"`
		Output     []struct {
			Type      string `json:"type"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		return nil, fmt.Errorf("decode responses payload: %w", err)
	}
	for _, item := range payload.Output {
		if item.Type == "function_call" && strings.TrimSpace(item.Arguments) != "" {
			if out, err := parseGeneratedMassJSON(item.Arguments); err == nil {
				return out, nil
			}
		}
	}
	if strings.TrimSpace(payload.OutputText) != "" {
		if out, err := parseGeneratedMassJSON(payload.OutputText); err == nil {
			return out, nil
		}
	}
	for _, item := range payload.Output {
		for _, part := range item.Content {
			if strings.TrimSpace(part.Text) != "" {
				if out, err := parseGeneratedMassJSON(part.Text); err == nil {
					return out, nil
				}
			}
		}
	}
	return nil, errors.New("responses model did not invoke generate_mass_email tool")
}

func (c *Client) generateMassViaCompletions(ctx context.Context, modelID, userInput string) (*GeneratedMassTemplate, error) {
	toolSchema := map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        "generate_mass_email",
			"description": "Generate a subject template and templated body using selected CSV column placeholders.",
			"parameters":  massEmailParametersSchema(),
		},
	}
	reqBody := map[string]any{
		"model": modelID,
		"messages": []map[string]string{
			{"role": "system", "content": massSystemInstruction},
			{"role": "user", "content": userInput},
		},
		"tools":       []any{toolSchema},
		"tool_choice": map[string]any{"type": "function", "function": map[string]any{"name": "generate_mass_email"}},
	}
	bodyBytes, err := c.postJSONWithRetry(ctx, c.baseURL()+"/chat/completions", reqBody)
	if err != nil {
		return nil, err
	}
	var completion struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					Function struct {
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(bodyBytes, &completion); err != nil {
		return nil, fmt.Errorf("decode completions payload: %w", err)
	}
	if len(completion.Choices) == 0 {
		return nil, errors.New("model returned no choices")
	}
	for _, tc := range completion.Choices[0].Message.ToolCalls {
		if strings.TrimSpace(tc.Function.Arguments) != "" {
			if out, err := parseGeneratedMassJSON(tc.Function.Arguments); err == nil {
				return out, nil
			}
		}
	}
	if strings.TrimSpace(completion.Choices[0].Message.Content) != "" {
		if out, err := parseGeneratedMassJSON(completion.Choices[0].Message.Content); err == nil {
			return out, nil
		}
	}
	return nil, errors.New("model did not invoke generate_mass_email tool")
}

func (c *Client) postJSONWithRetry(ctx context.Context, endpoint string, body any) ([]byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	attempts := c.maxRetries() + 1
	var lastErr error

	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("HTTP-Referer", "https://github.com/mars-mail/mars")
		req.Header.Set("X-Title", "MARS Mail Auto Reply Service")

		resp, err := c.httpClient().Do(req)
		if err != nil {
			lastErr = err
			if attempt == attempts-1 {
				return nil, lastErr
			}
			if sleepErr := sleepWithContext(ctx, c.backoffDuration(attempt, 0)); sleepErr != nil {
				return nil, sleepErr
			}
			continue
		}

		respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}

		if resp.StatusCode < 300 {
			return respBytes, nil
		}

		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
		apiErrVal := &apiError{
			StatusCode: resp.StatusCode,
			Message:    extractOpenRouterErrorMessage(respBytes),
			RetryAfter: retryAfter,
		}
		lastErr = apiErrVal

		if !isRetryableStatus(resp.StatusCode) || attempt == attempts-1 {
			return nil, apiErrVal
		}

		delay := c.backoffDuration(attempt, retryAfter)
		if sleepErr := sleepWithContext(ctx, delay); sleepErr != nil {
			return nil, sleepErr
		}
	}

	if lastErr == nil {
		lastErr = errors.New("openrouter request failed")
	}
	return nil, lastErr
}

func (c *Client) backoffDuration(attempt int, retryAfter time.Duration) time.Duration {
	delay := c.retryBaseDelay() * time.Duration(1<<attempt)
	if retryAfter > 0 {
		delay = retryAfter
	}
	const maxCap = 5 * time.Second
	if delay > maxCap {
		delay = maxCap
	}
	return delay
}

func isRetryableStatus(status int) bool {
	return status == http.StatusTooManyRequests ||
		status == http.StatusInternalServerError ||
		status == http.StatusBadGateway ||
		status == http.StatusServiceUnavailable ||
		status == http.StatusGatewayTimeout
}

func parseRetryAfter(val string) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil {
		d := time.Until(t)
		if d > 0 {
			return d
		}
	}
	return 0
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func extractOpenRouterError(status int, body []byte) string {
	msg := extractOpenRouterErrorMessage(body)
	if msg != "" {
		return fmt.Sprintf("status %d: %s", status, msg)
	}
	return fmt.Sprintf("status %d", status)
}

func extractOpenRouterErrorMessage(body []byte) string {
	var envelope struct {
		Error struct {
			Message  string         `json:"message"`
			Metadata map[string]any `json:"metadata"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil {
		msg := strings.TrimSpace(envelope.Error.Message)
		if msg == "" {
			msg = strings.TrimSpace(envelope.Message)
		}
		if raw, ok := envelope.Error.Metadata["raw"].(string); ok && strings.TrimSpace(raw) != "" && raw != msg {
			if msg != "" {
				return msg + " (" + strings.TrimSpace(raw) + ")"
			}
			return strings.TrimSpace(raw)
		}
		if msg != "" {
			return msg
		}
	}
	trimmed := strings.TrimSpace(string(body))
	if len(trimmed) > 200 {
		trimmed = trimmed[:200] + "..."
	}
	return trimmed
}

func parseGeneratedMARCJSON(raw string) (*GeneratedMARC, error) {
	cleaned := strings.TrimSpace(raw)
	if strings.HasPrefix(cleaned, "```") {
		if idx := strings.Index(cleaned, "\n"); idx != -1 {
			cleaned = cleaned[idx+1:]
		}
		cleaned = strings.TrimSuffix(strings.TrimSpace(cleaned), "```")
		cleaned = strings.TrimSpace(cleaned)
	}
	if start := strings.Index(cleaned, "{"); start != -1 {
		if end := strings.LastIndex(cleaned, "}"); end > start {
			cleaned = cleaned[start : end+1]
		}
	}

	var out GeneratedMARC
	if err := json.Unmarshal([]byte(cleaned), &out); err != nil {
		return nil, fmt.Errorf("invalid tool arguments: %w", err)
	}
	out.Name = strings.TrimSpace(out.Name)
	out.AutoReplyMessage = strings.TrimSpace(out.AutoReplyMessage)
	if out.Name == "" || out.AutoReplyMessage == "" {
		return nil, errors.New("incomplete MARC payload: missing name or auto_reply_message")
	}
	var cleanedKWs []string
	for _, kw := range out.Keywords {
		if t := strings.TrimSpace(kw); t != "" {
			cleanedKWs = append(cleanedKWs, t)
		}
	}
	out.Keywords = cleanedKWs
	out.MatchMode = strings.ToLower(strings.TrimSpace(out.MatchMode))
	if out.MatchMode != "any" && out.MatchMode != "all" {
		out.MatchMode = "all"
	}
	if out.ReplySubjectPrefix == "" {
		out.ReplySubjectPrefix = "RE: "
	}
	if out.CooldownHours <= 0 {
		out.CooldownHours = 168
	}
	return &out, nil
}

func parseGeneratedMassJSON(raw string) (*GeneratedMassTemplate, error) {
	cleaned := strings.TrimSpace(raw)
	if strings.HasPrefix(cleaned, "```") {
		if idx := strings.Index(cleaned, "\n"); idx != -1 {
			cleaned = cleaned[idx+1:]
		}
		cleaned = strings.TrimSuffix(strings.TrimSpace(cleaned), "```")
		cleaned = strings.TrimSpace(cleaned)
	}
	if start := strings.Index(cleaned, "{"); start != -1 {
		if end := strings.LastIndex(cleaned, "}"); end > start {
			cleaned = cleaned[start : end+1]
		}
	}
	var out GeneratedMassTemplate
	if err := json.Unmarshal([]byte(cleaned), &out); err != nil {
		return nil, fmt.Errorf("invalid tool arguments: %w", err)
	}
	out.SubjectTemplate = strings.TrimSpace(out.SubjectTemplate)
	out.BodyTemplate = strings.TrimSpace(out.BodyTemplate)
	if out.SubjectTemplate == "" || out.BodyTemplate == "" {
		return nil, errors.New("incomplete mass email payload: missing subject_template or body_template")
	}
	return &out, nil
}
