// Package ai wraps the official Google Gen AI Go SDK
// (google.golang.org/genai) with support for a pool of 1..100 API keys: if
// the current key hits a rate limit / transient error, the bot transparently
// switches to the next one.
package ai

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"strings"
	"time"

	"google.golang.org/genai"
)

// Client is a Gemini client with key rotation AND retry-with-backoff on
// rate-limit/transient errors: a 429/RESOURCE_EXHAUSTED/503 does not fail
// the request immediately. The SAME key is retried up to maxRetries more
// times with exponential backoff before the client rotates to the next
// key; the call only gives up once every key has exhausted its retries.
type Client struct {
	keys  []string
	model string
	idx   int // index of the key to start the next request with

	maxRetries int           // extra attempts per key on rate-limit/transient errors
	baseDelay  time.Duration // backoff before the 2nd attempt on a given key
	maxDelay   time.Duration // backoff ceiling
}

// Sane defaults if New (the simple constructor) is used instead of
// NewWithRetry.
const (
	defaultMaxRetries = 3
	defaultBaseDelay  = 2 * time.Second
	defaultMaxDelay   = 20 * time.Second
)

// ImagePart is a single screenshot attached as multimodal input alongside
// the text prompt. The data has already been validated and bounded by
// internal/attachments — only bytes whose signature actually matches an
// image end up here.
type ImagePart struct {
	MIMEType string
	Data     []byte
}

// New creates a client with the default retry settings (3 extra attempts
// per key, exponential backoff from 2s up to a 20s cap). keys is a list of
// 1..100 API keys, model is the model id, e.g. "gemini-flash-latest".
func New(keys []string, model string) *Client {
	return NewWithRetry(keys, model, defaultMaxRetries, defaultBaseDelay, defaultMaxDelay)
}

// NewWithRetry is New with explicit control over the rate-limit retry
// policy (wired to GEMINI_MAX_RETRIES / GEMINI_RETRY_BASE_DELAY_MS /
// GEMINI_RETRY_MAX_DELAY_MS via internal/config). maxRetries=0 disables
// retrying and falls back to the old "try each key exactly once" behavior.
func NewWithRetry(keys []string, model string, maxRetries int, baseDelay, maxDelay time.Duration) *Client {
	if maxRetries < 0 {
		maxRetries = 0
	}
	if baseDelay <= 0 {
		baseDelay = defaultBaseDelay
	}
	if maxDelay <= 0 {
		maxDelay = defaultMaxDelay
	}
	return &Client{keys: keys, model: model, maxRetries: maxRetries, baseDelay: baseDelay, maxDelay: maxDelay}
}

// WithModel returns a client with the same retry policy and keys for another task.
func (c *Client) WithModel(model string) *Client {
	if model == "" || model == c.model {
		return c
	}
	client := *c
	client.model = model
	return &client
}

// defaultMaxOutputTokens is the response budget for every call EXCEPT
// GenerateCode: the other flows (triage verdicts, discussion answers,
// agent-intent classification, agent file selection) return small, bounded
// JSON objects, so a generous-but-fixed cap is enough. GenerateCode uses
// its own, much larger, caller-supplied budget instead — see its doc
// comment.
const defaultMaxOutputTokens = 2048

// Generate sends the system prompt + user prompt and asks the model to
// respond with strict JSON (responseMimeType=application/json). On a
// rate-limit/transient error it automatically tries the next key in the
// pool. A thin wrapper over GenerateWithImages with no attachments, kept
// for callers that don't need screenshots.
func (c *Client) Generate(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	return c.GenerateWithImages(ctx, systemPrompt, userPrompt, nil)
}

// GenerateWithImages is the same as Generate, but also passes the model any
// screenshots (multimodal input) the user attached to the issue/PR.
// gemini-flash-latest and the rest of the Gemini 3.x line accept images
// natively in the same request as text.
func (c *Client) GenerateWithImages(ctx context.Context, systemPrompt, userPrompt string, images []ImagePart) (string, error) {
	return c.generate(ctx, systemPrompt, userPrompt, images, defaultMaxOutputTokens)
}

// GenerateCode is the code-generation variant used exclusively by the
// agent-command feature (internal/triage/agent.go, agent-enabled): same
// strict-JSON response shape as every other call, but with a
// caller-supplied, much larger MaxOutputTokens — a full file's content
// (sometimes several files) in one JSON response does not fit in
// defaultMaxOutputTokens the way a 1-4 sentence triage comment does.
// maxOutputTokens <= 0 falls back to defaultMaxOutputTokens rather than
// sending Gemini an invalid config.
func (c *Client) GenerateCode(ctx context.Context, systemPrompt, userPrompt string, maxOutputTokens int32) (string, error) {
	if maxOutputTokens <= 0 {
		maxOutputTokens = defaultMaxOutputTokens
	}
	return c.generate(ctx, systemPrompt, userPrompt, nil, maxOutputTokens)
}

// generate is the shared implementation behind GenerateWithImages and
// GenerateCode — key rotation AND per-key retry-with-backoff;
// maxOutputTokens is threaded down to tryOnce/tryKeyWithRetries.
func (c *Client) generate(ctx context.Context, systemPrompt, userPrompt string, images []ImagePart, maxOutputTokens int32) (string, error) {
	if len(c.keys) == 0 {
		return "", errors.New("GEMINI_API_KEYS is required for this operation")
	}

	var lastErr error
	for attempt := 0; attempt < len(c.keys); attempt++ {
		keyIdx := (c.idx + attempt) % len(c.keys)
		text, err := c.tryKeyWithRetries(ctx, keyIdx, systemPrompt, userPrompt, images, maxOutputTokens)
		if err == nil {
			c.idx = keyIdx // next call starts with this same working key
			return text, nil
		}
		lastErr = err
		if !isRateLimitOrTransient(err) {
			// Not a rate limit (e.g. an invalid request) — burning through
			// the rest of the keys would just repeat the same error.
			return "", err
		}
		log.Printf("gemini: key #%d unavailable after retries (rate limit/transient error), trying the next key: %v", keyIdx, err)
	}

	return "", fmt.Errorf("all %d gemini keys exhausted/unavailable (each retried up to %d time(s)): %w", len(c.keys), c.maxRetries, lastErr)
}

// tryKeyWithRetries calls tryOnce for a single key. On a rate-limit/
// transient error it does NOT give up immediately: it retries the same key
// up to c.maxRetries more times with exponential backoff (plus jitter)
// between attempts, honoring ctx cancellation while waiting. Only once
// those retries are exhausted does it return the error to the caller,
// which then rotates to the next key. A non-transient error (bad request,
// auth failure, invalid model, ...) is returned immediately without
// retrying — retrying it would just reproduce the same failure.
func (c *Client) tryKeyWithRetries(ctx context.Context, keyIdx int, systemPrompt, userPrompt string, images []ImagePart, maxOutputTokens int32) (string, error) {
	apiKey := c.keys[keyIdx]

	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		text, err := c.tryOnce(ctx, apiKey, systemPrompt, userPrompt, images, maxOutputTokens)
		if err == nil {
			return text, nil
		}
		lastErr = err
		if !isRateLimitOrTransient(err) {
			return "", err
		}
		if attempt == c.maxRetries {
			break
		}

		delay := backoffDelay(attempt, c.baseDelay, c.maxDelay)
		log.Printf("gemini: key #%d rate-limited/transient error (attempt %d/%d), retrying in %s: %v",
			keyIdx, attempt+1, c.maxRetries+1, delay.Round(time.Millisecond), err)

		select {
		case <-ctx.Done():
			return "", fmt.Errorf("gemini: context cancelled while backing off from a rate limit: %w", ctx.Err())
		case <-time.After(delay):
		}
	}
	return "", lastErr
}

// backoffDelay is exponential backoff (base * 2^attempt), capped at max,
// plus up to ~33% random jitter. Jitter matters because several Action runs
// (separate issues/PRs opened close together) can hit the same rate limit
// window in parallel; without it they'd all retry in lockstep and collide
// again.
func backoffDelay(attempt int, base, max time.Duration) time.Duration {
	if attempt > 30 {
		attempt = 30 // guard against overflow from an unreasonably high retry count
	}
	d := base * time.Duration(uint64(1)<<uint(attempt))
	if d <= 0 || d > max {
		d = max
	}
	jitter := time.Duration(rand.Int63n(int64(d)/3 + 1))
	return d + jitter
}

func (c *Client) tryOnce(ctx context.Context, apiKey, systemPrompt, userPrompt string, images []ImagePart, maxOutputTokens int32) (string, error) {
	// Code-generation calls (GenerateCode, large maxOutputTokens) genuinely
	// need longer to finish than a 1-4 sentence triage verdict — 60s is
	// tight for a multi-file response. Scale the per-attempt timeout with
	// the token budget instead of hardcoding one number for every call
	// shape.
	timeout := 60 * time.Second
	if maxOutputTokens > defaultMaxOutputTokens {
		timeout = 180 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client, err := genai.NewClient(cctx, &genai.ClientConfig{
		APIKey:  apiKey,
		Backend: genai.BackendGeminiAPI,
	})
	if err != nil {
		return "", fmt.Errorf("creating genai client: %w", err)
	}

	cfg := &genai.GenerateContentConfig{
		SystemInstruction: genai.NewContentFromText(systemPrompt, genai.RoleUser),
		ResponseMIMEType:  "application/json",
		MaxOutputTokens:   maxOutputTokens,
		// Temperature/TopP/TopK are intentionally left unset: for the
		// Gemini 3.x line, Google recommends not overriding the sampling
		// defaults — determinism here comes from the system prompt's
		// instructions, not from sampling parameters.
	}

	parts := make([]*genai.Part, 0, len(images)+1)
	parts = append(parts, genai.NewPartFromText(userPrompt))
	for _, img := range images {
		parts = append(parts, genai.NewPartFromBytes(img.Data, img.MIMEType))
	}
	contents := []*genai.Content{genai.NewContentFromParts(parts, genai.RoleUser)}

	resp, err := client.Models.GenerateContent(cctx, c.model, contents, cfg)
	if err != nil {
		return "", err
	}

	if resp == nil {
		return "", errors.New("gemini returned no response")
	}
	for _, candidate := range resp.Candidates {
		if candidate != nil && candidate.FinishReason == genai.FinishReasonMaxTokens {
			return "", errors.New("gemini response exceeded the output token budget")
		}
	}
	text := resp.Text()
	if strings.TrimSpace(text) == "" {
		return "", errors.New("model returned an empty response")
	}
	return text, nil
}

// isRateLimitOrTransient is a rough but practical check of whether the
// error text suggests a retry with the next key is worth it (429/quota/
// unavailable), versus a substantive error a retry won't fix.
func isRateLimitOrTransient(err error) bool {
	msg := strings.ToLower(err.Error())
	needles := []string{
		"429", "resource_exhausted", "rate limit", "quota",
		"unavailable", "503", "internal error", "500", "deadline exceeded",
	}
	for _, n := range needles {
		if strings.Contains(msg, n) {
			return true
		}
	}
	return false
}
