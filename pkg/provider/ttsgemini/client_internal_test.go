package ttsgemini

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/darkliquid/localrpg/pkg/config"
	"github.com/darkliquid/localrpg/pkg/entity"
	"github.com/darkliquid/localrpg/pkg/media"
)

func TestNewGeminiTTSClientTargetsV1Beta(t *testing.T) {
	t.Run("default env", func(t *testing.T) {
		t.Setenv("GOOGLE_GENAI_API_VERSION", "")
		c, err := NewGeminiTTSClient(config.TTSConfig{APIKey: "test-key"}, "")
		if err != nil {
			t.Fatalf("NewGeminiTTSClient: %v", err)
		}
		if got := c.client.ClientConfig().HTTPOptions.APIVersion; got != "v1beta" {
			t.Errorf("APIVersion = %q, want %q", got, "v1beta")
		}
	})

	t.Run("overrides GOOGLE_GENAI_API_VERSION=v1", func(t *testing.T) {
		t.Setenv("GOOGLE_GENAI_API_VERSION", "v1")
		c, err := NewGeminiTTSClient(config.TTSConfig{APIKey: "test-key"}, "")
		if err != nil {
			t.Fatalf("NewGeminiTTSClient: %v", err)
		}
		if got := c.client.ClientConfig().HTTPOptions.APIVersion; got != "v1beta" {
			t.Errorf("APIVersion = %q, want %q", got, "v1beta")
		}
	})
}

func TestNewGeminiTTSClientSynthesizeRejectsV1SpeechConfigError(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		body, _ := io.ReadAll(r.Body)

		var req struct {
			GenerationConfig map[string]any `json:"generationConfig"`
		}
		_ = json.Unmarshal(body, &req)

		if !strings.HasPrefix(r.URL.Path, "/v1beta/") {
			if _, hasSpeechConfig := req.GenerationConfig["speechConfig"]; hasSpeechConfig {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":{"code":400,"message":"Invalid JSON payload received. Unknown name \"speechConfig\" at 'generation_config': Cannot find field.","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.BadRequest","fieldViolations":[{"field":"generation_config","description":"Invalid JSON payload received. Unknown name \"speechConfig\" at 'generation_config': Cannot find field."}]}]}}`)
				return
			}
		}

		if r.URL.Path != "/v1beta/models/gemini-3.8-flash-tts:generateContent" {
			t.Errorf("request path = %q, want %q", r.URL.Path, "/v1beta/models/gemini-3.8-flash-tts:generateContent")
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"candidates": [
				{"content": {"parts": [{"inlineData": {"data": "UklGRiQAAABXQVZFZm10IBAAAAABAAEAQB8AAEAfAAABAAgAZGF0YQAAAAA=", "mimeType": "audio/wav"}}], "role": "model"}}
			]
		}`)
	}))
	defer server.Close()

	ttsClient, err := newGeminiTTSClient(config.TTSConfig{APIKey: "test-key"}, "", server.URL, server.Client())
	if err != nil {
		t.Fatalf("newGeminiTTSClient: %v", err)
	}

	ctx := context.Background()
	if _, err := ttsClient.Synthesize(ctx, "Hello adventurer.", &entity.VoiceConfig{VoiceID: "Aoede"}); err != nil {
		t.Fatalf("Synthesize failed: %v", err)
	}

	if _, err := ttsClient.SynthesizeGroup(ctx, []media.SpeakerLine{
		{SpeakerID: "narrator", Label: "Narrator", Voice: &entity.VoiceConfig{VoiceID: "Aoede"}, Text: "The tavern door swings open."},
		{SpeakerID: "guard", Label: "Guard", Voice: &entity.VoiceConfig{VoiceID: "Kore"}, Text: "Halt!"},
	}); err != nil {
		t.Fatalf("SynthesizeGroup failed: %v", err)
	}

	if len(paths) != 2 {
		t.Fatalf("expected 2 requests, got %d (%v)", len(paths), paths)
	}
}
