package geminillm_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/genai"

	"github.com/darkliquid/localrpg/pkg/harness"
	"github.com/darkliquid/localrpg/pkg/provider/geminillm"
	"github.com/darkliquid/localrpg/pkg/trace"
)

func TestResolveGeminiAPIKeyPriority(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	// 1. None provided
	key, err := harness.ResolveGeminiAPIKey("", "")
	if err == nil {
		t.Errorf("expected error when no key provided, got %q", key)
	}

	// 2. Fallback to GOOGLE_API_KEY env
	t.Setenv("GOOGLE_API_KEY", "env-google-key")
	key, err = harness.ResolveGeminiAPIKey("", "")
	if err != nil || key != "env-google-key" {
		t.Errorf("expected env-google-key, got %q (err: %v)", key, err)
	}

	// 3. GEMINI_API_KEY env overrides GOOGLE_API_KEY
	t.Setenv("GEMINI_API_KEY", "env-gemini-key")
	key, err = harness.ResolveGeminiAPIKey("", "")
	if err != nil || key != "env-gemini-key" {
		t.Errorf("expected env-gemini-key, got %q (err: %v)", key, err)
	}

	// 4. Shared provider key overrides env
	key, err = harness.ResolveGeminiAPIKey("", "shared-config-key")
	if err != nil || key != "shared-config-key" {
		t.Errorf("expected shared-config-key, got %q (err: %v)", key, err)
	}

	// 5. Role key overrides shared config key
	key, err = harness.ResolveGeminiAPIKey("role-override-key", "shared-config-key")
	if err != nil || key != "role-override-key" {
		t.Errorf("expected role-override-key, got %q (err: %v)", key, err)
	}
}

func TestGeminiProviderGenerate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodyStr := string(body)

		// Assert system instruction is sent
		if !strings.Contains(bodyStr, "You are the GM") {
			t.Errorf("expected body to contain system instruction, got: %s", bodyStr)
		}
		// Assert prompt text is sent
		if !strings.Contains(bodyStr, "Look around the tavern") {
			t.Errorf("expected body to contain prompt text, got: %s", bodyStr)
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"candidates": [
				{
					"content": {
						"parts": [
							{"thought": true, "text": "I should describe the fire and guests."},
							{"text": "The hearth crackles with welcoming warmth."}
						],
						"role": "model"
					},
					"finishReason": "STOP"
				}
			]
		}`)
	}))
	defer server.Close()

	ctx := context.Background()
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:     "test-key",
		Backend:    genai.BackendGeminiAPI,
		HTTPClient: server.Client(),
		HTTPOptions: genai.HTTPOptions{
			BaseURL: server.URL,
		},
	})
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	budget := 0
	provider, err := geminillm.NewGeminiProvider("test-gemini", geminillm.GeminiProviderOptions{
		Model:          "gemini-2.5-flash",
		APIKey:         "test-key",
		ThinkingBudget: &budget,
		Client:         client,
	})
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}

	resp, err := provider.Generate(ctx, harness.GenerateRequest{
		System: "You are the GM",
		Prompt: "Look around the tavern",
	})
	if err != nil {
		t.Fatalf("Generate error: %v", err)
	}

	// Thought must NOT be included in generated text
	if strings.Contains(resp.Text, "I should describe") {
		t.Errorf("expected thought to be filtered from text, got %q", resp.Text)
	}
	if !strings.Contains(resp.Text, "The hearth crackles") {
		t.Errorf("expected narration text, got %q", resp.Text)
	}
}

// A function call on the non-streaming path cannot be returned, because
// harness.GenerateResponse has no field for it. Dropping the call and returning the
// text alone would lose it silently, so Generate reports it instead.
func TestGeminiProviderGenerateRejectsToolCallsItCannotCarry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"candidates": [
				{
					"content": {
						"parts": [
							{"text": "Let me look that up."},
							{"functionCall": {"id": "call-1", "name": "get_entity", "args": {"id": "iron-gate"}}}
						],
						"role": "model"
					},
					"finishReason": "STOP"
				}
			]
		}`)
	}))
	defer server.Close()

	ctx := context.Background()
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  server.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: server.URL},
	})
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	budget := 0
	provider, err := geminillm.NewGeminiProvider("test-gemini", geminillm.GeminiProviderOptions{
		Model:          "gemini-2.5-flash",
		APIKey:         "test-key",
		ThinkingBudget: &budget,
		Client:         client,
	})
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}

	resp, err := provider.Generate(ctx, harness.GenerateRequest{Prompt: "What is at the gate?"})
	if err == nil {
		t.Fatalf("expected an error rather than a response that drops the call, got %+v", resp)
	}
	if !strings.Contains(err.Error(), "function call") {
		t.Errorf("expected the error to name the function call, got %q", err)
	}
	if resp != nil {
		t.Errorf("expected no response alongside the error, got %+v", resp)
	}
}

func TestGeminiProviderResolvesFunctionResponseNames(t *testing.T) {
	var gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"candidates": [
				{"content": {"parts": [{"text": "The gate stands open."}], "role": "model"}, "finishReason": "STOP"}
			]
		}`)
	}))
	defer server.Close()

	ctx := context.Background()
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:     "test-key",
		Backend:    genai.BackendGeminiAPI,
		HTTPClient: server.Client(),
		HTTPOptions: genai.HTTPOptions{
			BaseURL: server.URL,
		},
	})
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	provider, err := geminillm.NewGeminiProvider("test-gemini", geminillm.GeminiProviderOptions{
		Model:  "gemini-3.8-flash",
		APIKey: "test-key",
		Client: client,
	})
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}

	// Gemini commonly omits function-call ids, so the response must recover the
	// name positionally; a matching id is used when both sides carry one.
	_, err = provider.Generate(ctx, harness.GenerateRequest{
		Messages: []harness.Message{
			{Role: "user", Content: "Search the gate."},
			{Role: "assistant", ToolCalls: []harness.ToolCall{
				{ID: "call-1", Name: "get_entity", Arguments: `{"id":"iron-gate"}`},
				{Name: "search_entities", Arguments: `{"query":"gate"}`},
			}},
			{Role: "tool", ToolCallID: "call-1", Content: "iron-gate note"},
			{Role: "tool", Content: "2 matching entities"},
		},
	})
	if err != nil {
		t.Fatalf("Generate error: %v", err)
	}

	if !strings.Contains(gotBody, `"functionResponse"`) {
		t.Fatalf("expected a function response in the request, got: %s", gotBody)
	}
	if !strings.Contains(gotBody, `"name":"get_entity"`) {
		t.Errorf("expected the first response to resolve get_entity by id, got: %s", gotBody)
	}
	if !strings.Contains(gotBody, `"name":"search_entities"`) {
		t.Errorf("expected the second response to resolve search_entities positionally, got: %s", gotBody)
	}
	if strings.Contains(gotBody, `"functionResponse":{"response"`) {
		t.Errorf("function response must never carry an empty name, got: %s", gotBody)
	}
}

func TestGeminiProviderToolWithdrawnOrUnmatchedDoesNotSendEmptyFunctionResponse(t *testing.T) {
	var gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"candidates": [
				{"content": {"parts": [{"text": "You push the gate open and step into the courtyard."}], "role": "model"}, "finishReason": "STOP"}
			]
		}`)
	}))
	defer server.Close()

	ctx := context.Background()
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:     "test-key",
		Backend:    genai.BackendGeminiAPI,
		HTTPClient: server.Client(),
		HTTPOptions: genai.HTTPOptions{
			BaseURL: server.URL,
		},
	})
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	provider, err := geminillm.NewGeminiProvider("test-gemini", geminillm.GeminiProviderOptions{
		Model:  "gemini-3.8-flash",
		APIKey: "test-key",
		Client: client,
	})
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}

	// Tool message without a matching function call (e.g. tools withdrawn instruction)
	// must be sent as a text part, NEVER as a functionResponse with an empty name.
	_, err = provider.Generate(ctx, harness.GenerateRequest{
		Messages: []harness.Message{
			{Role: "user", Content: "Search the gate."},
			{Role: "assistant", ToolCalls: []harness.ToolCall{
				{ID: "call-1", Name: "get_entity", Arguments: `{"id":"iron-gate"}`},
			}},
			{Role: "tool", ToolCallID: "call-1", Content: "iron-gate note"},
			{Role: "tool", Content: "Tools are no longer available for this turn. Complete and submit the turn now (call submit_turn or provide your narration as text)."},
		},
	})
	if err != nil {
		t.Fatalf("Generate error: %v", err)
	}

	if strings.Contains(gotBody, `"functionResponse":{"response"`) || strings.Contains(gotBody, `"functionResponse":{"name":""`) {
		t.Errorf("function response must never carry an empty name: %s", gotBody)
	}
	if !strings.Contains(gotBody, `"name":"get_entity"`) {
		t.Errorf("expected get_entity function response: %s", gotBody)
	}
	if !strings.Contains(gotBody, "Tools are no longer available") {
		t.Errorf("expected tool withdrawal instruction to be sent as text: %s", gotBody)
	}
}

func TestGeminiProviderStreamSeparatesThoughtsAndEmitsTools(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", `{"candidates": [{"content": {"parts": [{"thought": true, "text": "Evaluating player action..."}], "role": "model"}}]}`)
		fmt.Fprintf(w, "data: %s\n\n", `{"candidates": [{"content": {"parts": [{"text": "The ancient door groans open."}], "role": "model"}}]}`)
		fmt.Fprintf(w, "data: %s\n\n", `{"candidates": [{"content": {"parts": [{"functionCall": {"id": "call-1", "name": "get_entity", "args": {"id": "iron-gate"}}}], "role": "model"}, "finishReason": "STOP"}]}`)
	}))
	defer server.Close()

	ctx := context.Background()
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:     "test-key",
		Backend:    genai.BackendGeminiAPI,
		HTTPClient: server.Client(),
		HTTPOptions: genai.HTTPOptions{
			BaseURL: server.URL,
		},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}

	provider, err := geminillm.NewGeminiProvider("test-gemini", geminillm.GeminiProviderOptions{
		Model:  "gemini-2.5-flash",
		APIKey: "test-key",
		Client: client,
	})
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}

	mem := trace.NewMemory(trace.LevelFull)
	provider.SetLogger(mem)

	out := make(chan harness.StreamChunk, 10)
	err = provider.Stream(ctx, harness.GenerateRequest{Prompt: "open door"}, out)
	if err != nil {
		t.Fatalf("Stream error: %v", err)
	}

	var chunks []harness.StreamChunk
	for c := range out {
		chunks = append(chunks, c)
	}

	// 1. Verify thoughts are NOT in stream chunks
	for _, chunk := range chunks {
		if strings.Contains(chunk.Text, "Evaluating player action") {
			t.Errorf("thought leaked into stream chunk: %s", chunk.Text)
		}
	}

	// 2. Verify narration text is in stream chunks
	foundNarration := false
	for _, chunk := range chunks {
		if strings.Contains(chunk.Text, "The ancient door groans") {
			foundNarration = true
		}
	}
	if !foundNarration {
		t.Errorf("expected narration chunk in stream")
	}

	// 3. Verify function call is parsed
	foundTool := false
	for _, chunk := range chunks {
		if len(chunk.ToolCalls) > 0 && chunk.ToolCalls[0].Name == "get_entity" {
			foundTool = true
			if !strings.Contains(chunk.ToolCalls[0].Arguments, "iron-gate") {
				t.Errorf("unexpected tool args: %s", chunk.ToolCalls[0].Arguments)
			}
		}
	}
	if !foundTool {
		t.Errorf("expected tool call in stream")
	}

	// 4. Verify thought was recorded in trace
	foundThoughtEvent := false
	for _, ev := range mem.Events() {
		if ev.Name == "gemini_thought" {
			if txt, ok := ev.Fields["text"].(string); ok && strings.Contains(txt, "Evaluating player action") {
				foundThoughtEvent = true
			}
		}
	}
	if !foundThoughtEvent {
		t.Errorf("expected gemini_thought trace event to be recorded")
	}
}

func TestGeminiErrorMapping(t *testing.T) {
	cases := []struct {
		errStr   string
		expected string
	}{
		{"401 Unauthorized: API key invalid", "gemini: invalid API key or permission denied"},
		{"429 RESOURCE_EXHAUSTED", "gemini: quota exceeded or rate limit reached"},
		{"404 NOT_FOUND: models/unknown", "gemini: model not found"},
	}

	for _, tc := range cases {
		mapped := geminillm.MapGeminiErrorForTest(errors.New(tc.errStr))
		if !strings.Contains(mapped.Error(), tc.expected) {
			t.Errorf("error %q mapped to %q, want %q", tc.errStr, mapped.Error(), tc.expected)
		}
	}
}

func TestMapGeminiErrorKeepsOriginal(t *testing.T) {
	err := geminillm.MapGeminiErrorForTest(errors.New("status 401: API key not valid"))
	if !strings.Contains(err.Error(), "API key not valid") {
		t.Fatalf("error %q dropped the provider message", err.Error())
	}
}

func TestGeminiProviderInteractionsSession(t *testing.T) {
	var receivedRequests []map[string]any
	var authHeaders []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaders = append(authHeaders, r.Header.Get("x-goog-api-key"))
		body, _ := io.ReadAll(r.Body)
		var reqMap map[string]any
		_ = json.Unmarshal(body, &reqMap)
		receivedRequests = append(receivedRequests, reqMap)

		w.Header().Set("Content-Type", "application/json")
		if prevID, ok := reqMap["previous_interaction_id"].(string); ok && prevID != "" {
			fmt.Fprint(w, `{
				"id": "interaction-turn-2",
				"output_text": "The goblin scowls and draws his blade.",
				"usage": {
					"total_cached_tokens": 128
				}
			}`)
		} else {
			fmt.Fprint(w, `{
				"id": "interaction-turn-1",
				"output_text": "You enter the dark dungeon.",
				"usage": {
					"total_cached_tokens": 0
				}
			}`)
		}
	}))
	defer server.Close()

	ctx := context.Background()
	provider, err := geminillm.NewGeminiProvider("test-gemini", geminillm.GeminiProviderOptions{
		Model:      "gemini-2.5-flash",
		APIKey:     "secret-api-key",
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}

	// 1. StartSession
	handle, err := provider.StartSession(ctx, harness.GenerateRequest{
		Prompt: "You are standing at the entrance.",
		System: "You are the GM.",
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if handle.ID != "interaction-turn-1" {
		t.Errorf("expected handle ID interaction-turn-1, got %q", handle.ID)
	}
	if handle.Response == nil || handle.Response.Text != "You enter the dark dungeon." {
		t.Errorf("unexpected StartSession response: %+v", handle.Response)
	}
	if len(receivedRequests) != 1 {
		t.Fatalf("expected 1 request, got %d", len(receivedRequests))
	}
	if receivedRequests[0]["previous_interaction_id"] != nil {
		t.Errorf("expected no previous_interaction_id in StartSession")
	}

	// 2. ContinueSession
	contResp, err := provider.ContinueSession(ctx, handle, harness.GenerateRequest{
		Prompt: "I approach the torchlight.",
	})
	if err != nil {
		t.Fatalf("ContinueSession: %v", err)
	}
	if contResp.SessionID != "interaction-turn-2" {
		t.Errorf("expected continued session ID interaction-turn-2, got %q", contResp.SessionID)
	}
	if contResp.CachedTokens != 128 {
		t.Errorf("expected 128 cached tokens, got %d", contResp.CachedTokens)
	}
	if contResp.Text != "The goblin scowls and draws his blade." {
		t.Errorf("unexpected ContinueSession text: %q", contResp.Text)
	}
	if len(receivedRequests) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(receivedRequests))
	}
	if receivedRequests[1]["previous_interaction_id"] != "interaction-turn-1" {
		t.Errorf("expected previous_interaction_id interaction-turn-1, got %v", receivedRequests[1]["previous_interaction_id"])
	}
	for i, header := range authHeaders {
		if header != "secret-api-key" {
			t.Errorf("request %d auth header = %q, want secret-api-key", i, header)
		}
	}
}

func TestGeminiProviderStreamCapturesAndPropagatesThoughtSignatures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// Chunk 1: Thought with a signature
		fmt.Fprintf(w, "data: %s\n\n", `{"candidates": [{"content": {"parts": [{"thought": true, "text": "Analyzing...", "thoughtSignature": "dGhvdWdodC1zaWc="}], "role": "model"}}]}`)
		// Chunk 2: Function call that should inherit or carry signature
		fmt.Fprintf(w, "data: %s\n\n", `{"candidates": [{"content": {"parts": [{"functionCall": {"name": "search_entities", "args": {"query": "gate"}}, "thoughtSignature": "ZnVuYy1zaWc="}], "role": "model"}, "finishReason": "STOP"}]}`)
	}))
	defer server.Close()

	ctx := context.Background()
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  server.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: server.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}

	provider, err := geminillm.NewGeminiProvider("test-gemini", geminillm.GeminiProviderOptions{
		Model:  "gemini-2.5-flash",
		APIKey: "test-key",
		Client: client,
	})
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}

	out := make(chan harness.StreamChunk, 10)
	if err := provider.Stream(ctx, harness.GenerateRequest{Prompt: "open"}, out); err != nil {
		t.Fatalf("Stream error: %v", err)
	}

	var foundCall *harness.ToolCall
	for chunk := range out {
		if len(chunk.ToolCalls) > 0 {
			foundCall = &chunk.ToolCalls[0]
		}
	}

	if foundCall == nil {
		t.Fatal("expected tool call in stream chunks")
	}
	if string(foundCall.Signature) != "func-sig" {
		t.Errorf("expected tool call signature 'func-sig', got %q", string(foundCall.Signature))
	}
}

func TestGeminiProviderStreamPropagatesSignatureFromThought(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// Chunk 1: Thought with a signature
		fmt.Fprintf(w, "data: %s\n\n", `{"candidates": [{"content": {"parts": [{"thought": true, "text": "Analyzing...", "thoughtSignature": "dGhvdWdodC1zaWc="}], "role": "model"}}]}`)
		// Chunk 2: Function call without its own signature
		fmt.Fprintf(w, "data: %s\n\n", `{"candidates": [{"content": {"parts": [{"functionCall": {"name": "search_entities", "args": {"query": "gate"}}}], "role": "model"}, "finishReason": "STOP"}]}`)
	}))
	defer server.Close()

	ctx := context.Background()
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  server.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: server.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}

	provider, err := geminillm.NewGeminiProvider("test-gemini", geminillm.GeminiProviderOptions{
		Model:  "gemini-2.5-flash",
		APIKey: "test-key",
		Client: client,
	})
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}

	out := make(chan harness.StreamChunk, 10)
	if err := provider.Stream(ctx, harness.GenerateRequest{Prompt: "open"}, out); err != nil {
		t.Fatalf("Stream error: %v", err)
	}

	var foundCall *harness.ToolCall
	for chunk := range out {
		if len(chunk.ToolCalls) > 0 {
			foundCall = &chunk.ToolCalls[0]
		}
	}

	if foundCall == nil {
		t.Fatal("expected tool call in stream chunks")
	}
	if string(foundCall.Signature) != "thought-sig" {
		t.Errorf("expected tool call signature 'thought-sig', got %q", string(foundCall.Signature))
	}
}

func TestGeminiProviderBuildContentsEchoesThoughtSignature(t *testing.T) {
	var gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"candidates": [{"content": {"parts": [{"text": "Done."}], "role": "model"}, "finishReason": "STOP"}]}`)
	}))
	defer server.Close()

	ctx := context.Background()
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  server.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: server.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}

	provider, err := geminillm.NewGeminiProvider("test-gemini", geminillm.GeminiProviderOptions{
		Model:  "gemini-2.5-flash",
		APIKey: "test-key",
		Client: client,
	})
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}

	// 1. Assistant message with a specific signature
	_, err = provider.Generate(ctx, harness.GenerateRequest{
		Messages: []harness.Message{
			{Role: "user", Content: "Search."},
			{Role: "assistant", ToolCalls: []harness.ToolCall{
				{ID: "call-1", Name: "search_entities", Arguments: `{"query":"gate"}`, Signature: []byte("my-custom-signature")},
			}},
			{Role: "tool", ToolCallID: "call-1", Content: "found gate"},
		},
	})
	if err != nil {
		t.Fatalf("Generate error: %v", err)
	}

	// "my-custom-signature" base64 is "bXktY3VzdG9tLXNpZ25hdHVyZQ=="
	if !strings.Contains(gotBody, `"thoughtSignature":"bXktY3VzdG9tLXNpZ25hdHVyZQ=="`) {
		t.Errorf("expected thoughtSignature for custom signature in request body, got: %s", gotBody)
	}

	// 2. Assistant message with empty signature should use skip_thought_signature_validator fallback
	_, err = provider.Generate(ctx, harness.GenerateRequest{
		Messages: []harness.Message{
			{Role: "user", Content: "Search."},
			{Role: "assistant", ToolCalls: []harness.ToolCall{
				{ID: "call-2", Name: "search_entities", Arguments: `{"query":"door"}`},
			}},
			{Role: "tool", ToolCallID: "call-2", Content: "found door"},
		},
	})
	if err != nil {
		t.Fatalf("Generate error: %v", err)
	}

	// "skip_thought_signature_validator" base64 is "c2tpcF90aG91Z2h0X3NpZ25hdHVyZV92YWxpZGF0b3I="
	if !strings.Contains(gotBody, `"thoughtSignature":"c2tpcF90aG91Z2h0X3NpZ25hdHVyZV92YWxpZGF0b3I="`) {
		t.Errorf("expected fallback thoughtSignature in request body, got: %s", gotBody)
	}
}

func TestGeminiProviderInteractionsStepsSchema(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/interactions" {
			t.Errorf("interactions path = %q, want %q", r.URL.Path, "/v1/interactions")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"id": "v1_test_interaction_step_id",
			"status": "completed",
			"steps": [
				{
					"signature": "thought-sig",
					"type": "thought"
				},
				{
					"type": "model_output",
					"content": [
						{
							"type": "text",
							"text": "The corridor ahead is shrouded in impenetrable mist."
						}
					]
				}
			],
			"usage": {
				"total_cached_tokens": 42
			}
		}`)
	}))
	defer server.Close()

	ctx := context.Background()
	provider, err := geminillm.NewGeminiProvider("test-gemini", geminillm.GeminiProviderOptions{
		Model:      "gemini-3.8-flash",
		APIKey:     "secret-api-key",
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}

	handle, err := provider.StartSession(ctx, harness.GenerateRequest{
		Prompt: "What do I see?",
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if handle.ID != "v1_test_interaction_step_id" {
		t.Errorf("expected handle ID v1_test_interaction_step_id, got %q", handle.ID)
	}
	if handle.Response == nil {
		t.Fatalf("expected non-nil Response in handle")
	}
	if handle.Response.Text != "The corridor ahead is shrouded in impenetrable mist." {
		t.Errorf("StartSession text = %q, want %q", handle.Response.Text, "The corridor ahead is shrouded in impenetrable mist.")
	}
	if handle.CachedTokens != 42 {
		t.Errorf("StartSession cached tokens = %d, want 42", handle.CachedTokens)
	}

	contResp, err := provider.ContinueSession(ctx, handle, harness.GenerateRequest{
		Prompt: "I step forward.",
	})
	if err != nil {
		t.Fatalf("ContinueSession: %v", err)
	}
	if contResp.Text != "The corridor ahead is shrouded in impenetrable mist." {
		t.Errorf("ContinueSession text = %q, want %q", contResp.Text, "The corridor ahead is shrouded in impenetrable mist.")
	}
}

func TestNewGeminiProviderDefaultClientTargetsV1(t *testing.T) {
	t.Setenv("GOOGLE_GENAI_API_VERSION", "")
	var gotPath string
	var gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		if strings.Contains(gotBody, `"thinkingBudget":0`) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"code":400,"message":"thinkingBudget 0 is not supported by gemini-3.8-flash","status":"INVALID_ARGUMENT"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"candidates": [
				{
					"content": {"parts": [{"text": "A lantern flickers in the rain."}], "role": "model"},
					"finishReason": "STOP"
				}
			]
		}`)
	}))
	defer server.Close()

	budget := 0
	provider, err := geminillm.NewGeminiProvider("test-gemini", geminillm.GeminiProviderOptions{
		Model:          "gemini-3.8-flash",
		APIKey:         "test-key",
		ThinkingBudget: &budget,
		BaseURL:        server.URL,
		HTTPClient:     server.Client(),
	})
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}

	resp, err := provider.Generate(context.Background(), harness.GenerateRequest{
		System: "You are the GM",
		Prompt: "Describe the gate.",
	})
	if err != nil {
		t.Fatalf("Generate failed (path=%q): %v", gotPath, err)
	}
	if gotPath != "/v1/models/gemini-3.8-flash:generateContent" {
		t.Errorf("request path = %q, want %q", gotPath, "/v1/models/gemini-3.8-flash:generateContent")
	}
	if strings.Contains(gotBody, "thinkingConfig") {
		t.Errorf("expected gemini-3.8-flash with thinking_budget 0 to omit thinkingConfig, got: %s", gotBody)
	}
	if resp.Text != "A lantern flickers in the rain." {
		t.Errorf("resp.Text = %q, want %q", resp.Text, "A lantern flickers in the rain.")
	}
}

func TestGeminiProviderDropsUnsupportedThinkingConfigOnRetry(t *testing.T) {
	t.Setenv("GOOGLE_GENAI_API_VERSION", "")
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "thinkingConfig") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"code":400,"message":"thinking_budget is not supported by this model","status":"INVALID_ARGUMENT"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"candidates": [
				{
					"content": {"parts": [{"text": "The gate opens."}], "role": "model"},
					"finishReason": "STOP"
				}
			]
		}`)
	}))
	defer server.Close()

	budget := 1024
	provider, err := geminillm.NewGeminiProvider("test-gemini", geminillm.GeminiProviderOptions{
		Model:          "gemini-2.0-flash",
		APIKey:         "test-key",
		ThinkingBudget: &budget,
		BaseURL:        server.URL,
		HTTPClient:     server.Client(),
	})
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}

	resp, err := provider.Generate(context.Background(), harness.GenerateRequest{Prompt: "Open the gate."})
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	if attempts != 2 {
		t.Errorf("attempts = %d, want 2", attempts)
	}
	if resp.Text != "The gate opens." {
		t.Errorf("resp.Text = %q, want %q", resp.Text, "The gate opens.")
	}
}
