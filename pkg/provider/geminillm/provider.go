package geminillm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"google.golang.org/genai"

	"github.com/darkliquid/localrpg/pkg/harness"
	"github.com/darkliquid/localrpg/pkg/provider"
	"github.com/darkliquid/localrpg/pkg/telemetry"
	"github.com/darkliquid/localrpg/pkg/trace"
)

// GeminiProvider talks to Google's Gemini API through the genai client. It is the
// one LLM provider here that holds a server-side interaction, so a turn can
// continue from where the last one stopped instead of resending the prompt.
type GeminiProvider struct {
	id                 string
	model              string
	apiKey             string
	thinkingBudget     *int
	temperature        *float64
	topP               *float64
	topK               *int
	maxTokens          *int
	client             *genai.Client
	httpClient         *http.Client
	baseURL            string
	logger             trace.Logger
	chunkLimitOverride int
}

// GeminiProviderOptions configures one Gemini provider. Everything except the key
// and the model has a default, and the client fields exist so a test can point
// the provider at its own server.
type GeminiProviderOptions struct {
	Model          string
	APIKey         string
	ThinkingBudget *int
	Temperature    *float64
	TopP           *float64
	TopK           *int
	MaxTokens      *int
	Client         *genai.Client // Optional client override for testing
	HTTPClient     *http.Client  // Optional HTTP client override for testing
	BaseURL        string        // Optional baseURL override for testing
}

// NewGeminiProvider builds a provider for one model, creating the API client
// unless the options supply one. An empty model takes the provider's default.
func NewGeminiProvider(id string, opts GeminiProviderOptions) (*GeminiProvider, error) {
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = "gemini-2.5-flash"
	}

	baseURL := strings.TrimRight(opts.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://generativelanguage.googleapis.com"
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Transport: telemetry.HTTPTransport(nil)}
	}

	apiKey := opts.APIKey
	client := opts.Client
	if client == nil {
		ctx := context.Background()
		var httpOpts genai.HTTPOptions
		if strings.TrimSpace(opts.BaseURL) != "" {
			httpOpts.BaseURL = baseURL
		}
		var err error
		client, err = genai.NewClient(ctx, &genai.ClientConfig{
			APIKey:      apiKey,
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  httpClient,
			HTTPOptions: httpOpts,
		})
		if err != nil {
			return nil, fmt.Errorf("gemini: create client: %w", err)
		}
	}

	return &GeminiProvider{
		id:             id,
		model:          model,
		apiKey:         apiKey,
		thinkingBudget: opts.ThinkingBudget,
		temperature:    opts.Temperature,
		topP:           opts.TopP,
		topK:           opts.TopK,
		maxTokens:      opts.MaxTokens,
		client:         client,
		httpClient:     httpClient,
		baseURL:        baseURL,
	}, nil
}

// ID is the configured provider id.
func (g *GeminiProvider) ID() string {
	return g.id
}

// Model is the model this provider calls, which the turn's context records so a
// later turn can tell whether the model changed underneath it.
func (g *GeminiProvider) Model() string {
	return g.model
}

// StartSession opens a server-side interaction and returns the first reply in the
// same call, so there is no round trip that produces nothing.
func (g *GeminiProvider) StartSession(ctx context.Context, req harness.GenerateRequest) (*harness.SessionHandle, error) {
	id, text, cachedTokens, err := g.callInteractions(ctx, "", req)
	if err != nil {
		return nil, err
	}
	return &harness.SessionHandle{
		ID:           id,
		CachedTokens: cachedTokens,
		Response: &harness.GenerateResponse{
			Text:         text,
			SessionID:    id,
			CachedTokens: cachedTokens,
		},
	}, nil
}

// ContinueSession continues a stored interaction, so the model keeps the
// conversation instead of being sent the whole prompt again.
func (g *GeminiProvider) ContinueSession(ctx context.Context, session *harness.SessionHandle, req harness.GenerateRequest) (*harness.GenerateResponse, error) {
	prevID := ""
	if session != nil {
		prevID = session.ID
	}
	id, text, cachedTokens, err := g.callInteractions(ctx, prevID, req)
	if err != nil {
		return nil, err
	}
	return &harness.GenerateResponse{
		Text:         text,
		SessionID:    id,
		CachedTokens: cachedTokens,
	}, nil
}

// interactionsReply is what the interactions endpoint answers with: the id of the
// interaction to continue from, the model's text wherever the provider put it, the cached
// tokens it billed, and an error when the reply is a document about one.
type interactionsReply struct {
	ID         string `json:"id"`
	OutputText string `json:"output_text"`
	Outputs    []struct {
		Text string `json:"text"`
		Type string `json:"type"`
	} `json:"outputs"`
	Steps []struct {
		Type    string `json:"type"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"steps"`
	Usage struct {
		TotalCachedTokens int `json:"total_cached_tokens"`
	} `json:"usage"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (g *GeminiProvider) callInteractions(ctx context.Context, prevInteractionID string, req harness.GenerateRequest) (string, string, int, error) {
	bodyBytes, err := json.Marshal(g.interactionsPayload(prevInteractionID, req))
	if err != nil {
		return "", "", 0, fmt.Errorf("gemini interactions: marshal request: %w", err)
	}

	respBytes, err := g.postInteractions(ctx, bodyBytes)
	if err != nil {
		return "", "", 0, err
	}

	var parsed interactionsReply
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return "", "", 0, fmt.Errorf("gemini interactions: decode response: %w", err)
	}
	if parsed.Error != nil {
		return "", "", 0, mapGeminiError(errors.New(parsed.Error.Message))
	}

	return parsed.ID, interactionsText(parsed), parsed.Usage.TotalCachedTokens, nil
}

// interactionsPayload is the body the interactions endpoint is sent: the model, the prompt,
// the interaction to continue from when there is one, the system instruction when there is
// one, and the generation settings that were actually set.
func (g *GeminiProvider) interactionsPayload(prevInteractionID string, req harness.GenerateRequest) map[string]any {
	payload := map[string]any{
		"model": g.model,
		"input": req.PromptText(),
	}
	if prevInteractionID != "" {
		payload["previous_interaction_id"] = prevInteractionID
	}
	if req.System != "" {
		payload["system_instruction"] = req.System
	}

	genConfig := make(map[string]any)
	if req.Temperature > 0 {
		genConfig["temperature"] = req.Temperature
	} else if g.temperature != nil {
		genConfig["temperature"] = *g.temperature
	}
	if req.MaxTokens > 0 {
		genConfig["max_output_tokens"] = req.MaxTokens
	} else if g.maxTokens != nil {
		genConfig["max_output_tokens"] = *g.maxTokens
	}
	if len(genConfig) > 0 {
		payload["generation_config"] = genConfig
	}
	return payload
}

// postInteractions sends the body and returns the response, mapped into this application's
// own failure vocabulary rather than the provider's. A client that was never configured
// falls back to the standard one.
func (g *GeminiProvider) postInteractions(ctx context.Context, bodyBytes []byte) ([]byte, error) {
	url := fmt.Sprintf("%s/v1/interactions", strings.TrimRight(g.baseURL, "/"))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("gemini interactions: new request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if g.apiKey != "" {
		httpReq.Header.Set("x-goog-api-key", g.apiKey)
	}

	client := g.httpClient
	if client == nil {
		client = http.DefaultClient
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, mapGeminiError(err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, provider.MaxProviderDetailBytes))
	if err != nil {
		return nil, fmt.Errorf("gemini interactions: read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, mapGeminiError(fmt.Errorf("status %d: %s", resp.StatusCode, string(respBytes)))
	}
	return respBytes, nil
}

// interactionsText is the model's text. The field it arrives in depends on how the
// interaction was asked for: output_text for a plain one, and otherwise the model_output
// steps, with anything the provider left in outputs appended after them.
func interactionsText(parsed interactionsReply) string {
	if parsed.OutputText != "" {
		return parsed.OutputText
	}

	var sb strings.Builder
	for _, step := range parsed.Steps {
		if step.Type == "model_output" || step.Type == "" {
			for _, c := range step.Content {
				if c.Text != "" {
					sb.WriteString(c.Text)
				}
			}
		}
	}
	for _, out := range parsed.Outputs {
		if out.Text != "" {
			sb.WriteString(out.Text)
		}
	}
	return sb.String()
}

// ToolCallerCapable reports that this provider accepts tool declarations, which it
// does through the API's function calling.
func (g *GeminiProvider) ToolCallerCapable() bool {
	return true
}

// SupportsThinking reports that this provider accepts a reasoning budget.
func (g *GeminiProvider) SupportsThinking() bool {
	return true
}

// SetLogger attaches a trace sink. A nil logger records nothing.
func (g *GeminiProvider) SetLogger(logger trace.Logger) {
	g.logger = trace.OrNil(logger)
}

// SetChunkLimit overrides the provider's default streaming chunk limit.
func (g *GeminiProvider) SetChunkLimit(limit int) {
	g.chunkLimitOverride = limit
}

func (g *GeminiProvider) buildGenerateConfig(req harness.GenerateRequest) *genai.GenerateContentConfig {
	cfg := &genai.GenerateContentConfig{}

	// System instruction
	if sys := strings.TrimSpace(req.System); sys != "" {
		cfg.SystemInstruction = &genai.Content{
			Parts: []*genai.Part{{Text: sys}},
		}
	}

	// Temperature
	if req.Temperature > 0 {
		temp := float32(req.Temperature)
		cfg.Temperature = &temp
	} else if g.temperature != nil {
		temp := float32(*g.temperature)
		cfg.Temperature = &temp
	}

	// Max tokens
	if req.MaxTokens > 0 {
		cfg.MaxOutputTokens = int32(req.MaxTokens)
	} else if g.maxTokens != nil {
		cfg.MaxOutputTokens = int32(*g.maxTokens)
	}

	// TopP and TopK
	if g.topP != nil {
		topP := float32(*g.topP)
		cfg.TopP = &topP
	}

	// Forced tool use, for the mechanics cadence floor.
	switch req.ToolChoice {
	case "required":
		cfg.ToolConfig = &genai.ToolConfig{FunctionCallingConfig: &genai.FunctionCallingConfig{Mode: genai.FunctionCallingConfigModeAny}}
	case "none":
		cfg.ToolConfig = &genai.ToolConfig{FunctionCallingConfig: &genai.FunctionCallingConfig{Mode: genai.FunctionCallingConfigModeNone}}
	}
	if g.topK != nil {
		topK := float32(*g.topK)
		cfg.TopK = &topK
	}

	cfg.ThinkingConfig = g.buildThinkingConfig()

	// Tools
	if len(req.Tools) > 0 {
		var declarations []*genai.FunctionDeclaration
		for _, tool := range req.Tools {
			decl := &genai.FunctionDeclaration{
				Name:                 tool.Name,
				Description:          tool.Description,
				ParametersJsonSchema: tool.Parameters,
			}
			declarations = append(declarations, decl)
		}
		cfg.Tools = []*genai.Tool{
			{FunctionDeclarations: declarations},
		}
	}

	return cfg
}

func (g *GeminiProvider) buildThinkingConfig() *genai.ThinkingConfig {
	if g.thinkingBudget == nil {
		return nil
	}
	budget := *g.thinkingBudget
	if budget == 0 {
		// Only Gemini 2.5 models accept thinkingBudget: 0 to turn thinking off;
		// Gemini 3+ (e.g. gemini-3.8-flash), Gemini 2.0, and Gemma models reject it
		// with INVALID_ARGUMENT, and IncludeThoughts defaults to false when omitted.
		if !strings.HasPrefix(strings.ToLower(g.model), "gemini-2.5") {
			return nil
		}
		return &genai.ThinkingConfig{
			ThinkingBudget:  genai.Ptr(int32(0)),
			IncludeThoughts: false,
		}
	}
	if budget > 0 {
		return &genai.ThinkingConfig{
			ThinkingBudget:  genai.Ptr(int32(budget)),
			IncludeThoughts: true,
		}
	}
	// -1 indicates dynamic thinking
	return &genai.ThinkingConfig{
		IncludeThoughts: true,
	}
}

// pendingToolCall is an assistant function call waiting for its answer. Gemini matches a
// response to its call by name, while the harness message carries only the id, so the name
// is remembered here until the answer arrives.
type pendingToolCall struct {
	id   string
	name string
}

// geminiContents builds the conversation Gemini is sent, one message at a time. It carries
// the parts as they accumulate, because a run of messages from the same speaker is one
// content block rather than several.
type geminiContents struct {
	contents []*genai.Content
	pending  []pendingToolCall
}

func (g *GeminiProvider) buildContents(req harness.GenerateRequest) []*genai.Content {
	if len(req.Messages) == 0 {
		return singleUserContent(req.PromptText())
	}

	contents := &geminiContents{}
	for _, msg := range req.Messages {
		switch msg.Role {
		case "system":
			// Handled in SystemInstruction
			continue
		case "user":
			contents.addPart(&genai.Part{Text: msg.Content})
		case "assistant":
			contents.addAssistant(msg)
		case "tool":
			contents.addToolResponse(msg)
		}
	}
	return contents.contents
}

// singleUserContent is a request's own prompt as the one user turn of a conversation, or
// nothing at all when the prompt is empty.
func singleUserContent(promptText string) []*genai.Content {
	if promptText == "" {
		return nil
	}
	return []*genai.Content{
		{
			Role:  "user",
			Parts: []*genai.Part{{Text: promptText}},
		},
	}
}

// addPart appends a part to the run of user parts in progress, starting a new content block
// when the last one belongs to the model.
func (b *geminiContents) addPart(part *genai.Part) {
	if len(b.contents) > 0 && b.contents[len(b.contents)-1].Role == "user" {
		b.contents[len(b.contents)-1].Parts = append(b.contents[len(b.contents)-1].Parts, part)
		return
	}
	b.contents = append(b.contents, &genai.Content{
		Role:  "user",
		Parts: []*genai.Part{part},
	})
}

// addAssistant appends one assistant message: its text, then a function call per call it
// made, each carrying the thought signature the provider gave it. Every call is remembered
// so the answer that follows can be matched to it.
func (b *geminiContents) addAssistant(msg harness.Message) {
	var parts []*genai.Part
	if strings.TrimSpace(msg.Content) != "" {
		parts = append(parts, &genai.Part{Text: msg.Content})
	}
	for _, tc := range msg.ToolCalls {
		var args map[string]any
		_ = json.Unmarshal([]byte(tc.Arguments), &args)
		sig := tc.Signature
		if len(sig) == 0 {
			sig = []byte("skip_thought_signature_validator")
		}
		parts = append(parts, &genai.Part{
			FunctionCall: &genai.FunctionCall{
				ID:   tc.ID,
				Name: tc.Name,
				Args: args,
			},
			ThoughtSignature: sig,
		})
		b.pending = append(b.pending, pendingToolCall{id: tc.ID, name: tc.Name})
	}
	if len(parts) == 0 {
		return
	}

	if len(b.contents) > 0 && b.contents[len(b.contents)-1].Role == "model" {
		b.contents[len(b.contents)-1].Parts = append(b.contents[len(b.contents)-1].Parts, parts...)
		return
	}
	b.contents = append(b.contents, &genai.Content{
		Role:  "model",
		Parts: parts,
	})
}

// addToolResponse appends the answer to one function call, named after the call it answers.
// An answer with no call behind it is sent as text instead, because Gemini rejects a
// function response with an empty name.
func (b *geminiContents) addToolResponse(msg harness.Message) {
	var respMap map[string]any
	if err := json.Unmarshal([]byte(msg.Content), &respMap); err != nil {
		respMap = map[string]any{"result": msg.Content}
	}

	call := b.matchToolCall(msg.ToolCallID)
	if call.name == "" {
		// No matching function call. Never send an empty function response
		// name to Gemini as it violates the schema (400 INVALID_ARGUMENT: Name cannot be empty).
		// Send as text instead.
		if msg.Content != "" {
			b.addPart(&genai.Part{Text: msg.Content})
		}
		return
	}

	response := &genai.FunctionResponse{
		Name:     call.name,
		Response: respMap,
	}
	if call.id != "" && call.id == msg.ToolCallID {
		response.ID = call.id
	}
	b.addPart(&genai.Part{FunctionResponse: response})
}

// matchToolCall takes the pending call an answer belongs to off the list. A matching id
// wins, and with no id, or none that matches, the calls are answered in the order they were
// made, which is the common case for Gemini.
func (b *geminiContents) matchToolCall(toolCallID string) pendingToolCall {
	matchIndex := -1
	if toolCallID != "" {
		for i, candidate := range b.pending {
			if candidate.id == toolCallID {
				matchIndex = i
				break
			}
		}
	}
	if matchIndex < 0 && len(b.pending) > 0 {
		matchIndex = 0
	}
	if matchIndex < 0 {
		return pendingToolCall{}
	}

	call := b.pending[matchIndex]
	b.pending = append(b.pending[:matchIndex], b.pending[matchIndex+1:]...)
	return call
}

// isUnsupportedThinkingError reports whether a 400 / INVALID_ARGUMENT response
// rejected ThinkingConfig for the selected model, so callers can retry once
// without it.
func isUnsupportedThinkingError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "invalid_argument") && !strings.Contains(msg, "400") {
		return false
	}
	for _, marker := range []string{"thinkingconfig", "thinking_config", "thinkingbudget", "thinking_budget", "thinking"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// Generate makes one non-streaming call and returns the whole reply.
func (g *GeminiProvider) Generate(ctx context.Context, req harness.GenerateRequest) (*harness.GenerateResponse, error) {
	cfg := g.buildGenerateConfig(req)
	contents := g.buildContents(req)

	resp, err := g.client.Models.GenerateContent(ctx, g.model, contents, cfg)
	if err != nil && cfg.ThinkingConfig != nil && isUnsupportedThinkingError(err) {
		retryCfg := *cfg
		retryCfg.ThinkingConfig = nil
		resp, err = g.client.Models.GenerateContent(ctx, g.model, contents, &retryCfg)
	}
	if err != nil {
		return nil, mapGeminiError(err)
	}

	var lastThoughtSignature []byte
	var sb strings.Builder
	var toolCalls []harness.ToolCall
	for _, cand := range resp.Candidates {
		if cand.Content == nil {
			continue
		}
		for _, part := range cand.Content.Parts {
			if len(part.ThoughtSignature) > 0 {
				lastThoughtSignature = part.ThoughtSignature
			}
			if part.Thought {
				continue
			}
			if part.Text != "" {
				sb.WriteString(part.Text)
			}
			if part.FunctionCall != nil {
				sig := part.ThoughtSignature
				if len(sig) == 0 {
					sig = lastThoughtSignature
				}
				argsBytes, err := json.Marshal(part.FunctionCall.Args)
				if err != nil {
					return nil, fmt.Errorf("marshal function call arguments for %q: %w", part.FunctionCall.Name, err)
				}
				toolCalls = append(toolCalls, harness.ToolCall{
					ID:        part.FunctionCall.ID,
					Name:      part.FunctionCall.Name,
					Arguments: string(argsBytes),
					Signature: sig,
				})
			}
		}
	}

	// harness.GenerateResponse has no field for tool calls, and every production
	// tool-using turn goes through Stream, which passes req.Tools and can return
	// them (see the generation loop in pkg/engine/orchestrator.go). So a function
	// call reaching this path is a request this path cannot satisfy. Returning the
	// text alone would drop the call silently, so say so instead.
	if len(toolCalls) > 0 {
		return nil, fmt.Errorf("the model returned %d function call(s), which the non-streaming path cannot carry; use Stream", len(toolCalls))
	}

	return &harness.GenerateResponse{Text: sb.String(), Usage: usageFromMetadata(g.model, resp.UsageMetadata)}, nil
}

// Stream forwards the reply as it arrives.
func (g *GeminiProvider) Stream(ctx context.Context, req harness.GenerateRequest, out chan<- harness.StreamChunk) error {
	defer close(out)

	cfg := g.buildGenerateConfig(req)
	contents := g.buildContents(req)

	if err := g.streamOnce(ctx, contents, cfg, out, true); err != nil {
		mappedErr := mapGeminiError(err)
		out <- harness.StreamChunk{Error: mappedErr, Done: true}
		return mappedErr
	}
	return nil
}

func (g *GeminiProvider) streamOnce(ctx context.Context, contents []*genai.Content, cfg *genai.GenerateContentConfig, out chan<- harness.StreamChunk, allowThinkingRetry bool) error {
	iter := g.client.Models.GenerateContentStream(ctx, g.model, contents, cfg)

	var lastThoughtSignature []byte
	var usage *harness.Usage
	emitted := false
	for resp, err := range iter {
		if err != nil {
			if !emitted && allowThinkingRetry && cfg.ThinkingConfig != nil && isUnsupportedThinkingError(err) {
				retryCfg := *cfg
				retryCfg.ThinkingConfig = nil
				return g.streamOnce(ctx, contents, &retryCfg, out, false)
			}
			return err
		}
		if u := usageFromMetadata(g.model, resp.UsageMetadata); u != nil {
			usage = u
		}

		for _, cand := range resp.Candidates {
			if cand.Content == nil {
				continue
			}

			var toolCalls []harness.ToolCall
			var textParts []string

			for _, part := range cand.Content.Parts {
				if len(part.ThoughtSignature) > 0 {
					lastThoughtSignature = part.ThoughtSignature
				}

				if part.Thought {
					if g.logger != nil && part.Text != "" {
						g.logger.Event("gemini_thought", map[string]any{
							"text": part.Text,
						})
					}
					continue
				}

				if part.Text != "" {
					textParts = append(textParts, part.Text)
				}

				if part.FunctionCall != nil {
					sig := part.ThoughtSignature
					if len(sig) == 0 {
						sig = lastThoughtSignature
					}
					argsBytes, _ := json.Marshal(part.FunctionCall.Args)
					toolCalls = append(toolCalls, harness.ToolCall{
						ID:        part.FunctionCall.ID,
						Name:      part.FunctionCall.Name,
						Arguments: string(argsBytes),
						Signature: sig,
					})
				}
			}

			if len(textParts) > 0 || len(toolCalls) > 0 {
				emitted = true
				out <- harness.StreamChunk{
					Text:      strings.Join(textParts, ""),
					ToolCalls: toolCalls,
				}
			}
		}
	}

	out <- harness.StreamChunk{Done: true, Usage: usage}
	return nil
}

// usageFromMetadata maps a genai usage block into the harness shape, so a
// provider's token counts reach the usage ledger.
func usageFromMetadata(model string, meta *genai.GenerateContentResponseUsageMetadata) *harness.Usage {
	if meta == nil {
		return nil
	}
	return &harness.Usage{
		Model:        model,
		InputTokens:  int(meta.PromptTokenCount),
		OutputTokens: int(meta.CandidatesTokenCount),
	}
}

func mapGeminiError(err error) error {
	if err == nil {
		return nil
	}
	errStr := provider.TruncateDetailString(err.Error())
	if strings.Contains(errStr, "401") || strings.Contains(errStr, "403") || strings.Contains(errStr, "PERMISSION_DENIED") {
		return fmt.Errorf("gemini: invalid API key or permission denied; check providers.gemini.api_key or GEMINI_API_KEY (provider: %s)", errStr)
	}
	if strings.Contains(errStr, "429") || strings.Contains(errStr, "RESOURCE_EXHAUSTED") {
		return fmt.Errorf("gemini: quota exceeded or rate limit reached; check your Google AI Studio plan and credits (provider: %s)", errStr)
	}
	if strings.Contains(errStr, "404") || strings.Contains(errStr, "NOT_FOUND") {
		return fmt.Errorf("gemini: model not found (provider: %s)", errStr)
	}
	return fmt.Errorf("gemini: request failed: %w", err)
}

// MapGeminiErrorForTest exposes the provider's error mapping to the tests that pin
// it, because the class an error is mapped to decides whether the engine retries
// or gives up on the turn.
func MapGeminiErrorForTest(err error) error {
	return mapGeminiError(err)
}
