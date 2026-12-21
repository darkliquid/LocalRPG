package imagegemini

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/darkliquid/localrpg/pkg/config"
)

func TestNewGeminiImageClientTargetsV1(t *testing.T) {
	t.Setenv("GOOGLE_GENAI_API_VERSION", "")
	c, err := NewGeminiImageClient(config.ImageConfig{APIKey: "test-key"}, "")
	if err != nil {
		t.Fatalf("NewGeminiImageClient: %v", err)
	}
	if got := c.client.ClientConfig().HTTPOptions.APIVersion; got != "v1" {
		t.Errorf("APIVersion = %q, want %q", got, "v1")
	}

	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.URL.Path != "/v1/models/gemini-3.1-flash-image:generateContent" {
			t.Errorf("request path = %q, want %q", r.URL.Path, "/v1/models/gemini-3.1-flash-image:generateContent")
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"candidates": [
				{"content": {"parts": [{"inlineData": {"data": "/9j/4AAQSkZJRg==", "mimeType": "image/jpeg"}}], "role": "model"}}
			]
		}`)
	}))
	defer server.Close()

	imgClient, err := newGeminiImageClient(config.ImageConfig{
		APIKey:      "test-key",
		Model:       "gemini-3.1-flash-image",
		AspectRatio: "16:9",
	}, "", server.URL, server.Client())
	if err != nil {
		t.Fatalf("newGeminiImageClient: %v", err)
	}

	if _, err := imgClient.GenerateImage(context.Background(), "misty mountain keep"); err != nil {
		t.Fatalf("GenerateImage failed (path=%q): %v", gotPath, err)
	}
}
