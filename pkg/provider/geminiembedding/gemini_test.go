package geminiembedding

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGeminiEmbeddingConfig(t *testing.T) {
	client := NewClient(ClientConfig{
		APIKey: "fake-key",
	})
	if client.ID() != "gemini-embedding" {
		t.Errorf("expected ID gemini-embedding, got %s", client.ID())
	}
	if client.model != "gemini-embedding-001" {
		t.Errorf("expected default model gemini-embedding-001, got %s", client.model)
	}
	if client.Dimensions() != 768 {
		t.Errorf("expected 768 dimensions by default, got %d", client.Dimensions())
	}

	custom := NewClient(ClientConfig{
		APIKey:     "fake-key",
		Model:      "gemini-embedding-001",
		Dimensions: 1536,
	})
	if custom.Dimensions() != 1536 {
		t.Errorf("expected 1536 custom dimensions, got %d", custom.Dimensions())
	}
}

func TestGeminiEmbeddingTargetsV1(t *testing.T) {
	t.Setenv("GOOGLE_GENAI_API_VERSION", "")
	var gotPath string
	var gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		if r.URL.Path != "/v1/models/gemini-embedding-001:batchEmbedContents" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":404,"message":"unexpected path","status":"NOT_FOUND"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"embeddings":[{"values":[0.1,0.2,0.3]}]}`)
	}))
	defer server.Close()

	client := &Client{
		apiKey:     "test-key",
		model:      "gemini-embedding-001",
		dimensions: 768,
		baseURL:    server.URL,
		httpClient: server.Client(),
	}

	vecs, err := client.Embed(context.Background(), []string{"hello"})
	if err != nil {
		t.Fatalf("Embed failed (path=%q): %v", gotPath, err)
	}
	if gotPath != "/v1/models/gemini-embedding-001:batchEmbedContents" {
		t.Errorf("request path = %q, want %q", gotPath, "/v1/models/gemini-embedding-001:batchEmbedContents")
	}
	if !strings.Contains(gotBody, `"outputDimensionality":768`) {
		t.Errorf("expected outputDimensionality 768 in request body, got: %s", gotBody)
	}
	if len(vecs) != 1 || len(vecs[0]) != 3 {
		t.Fatalf("unexpected embeddings: %#v", vecs)
	}
}
