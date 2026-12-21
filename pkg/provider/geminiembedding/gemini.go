package geminiembedding

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/darkliquid/localrpg/pkg/embeddings"
	"github.com/darkliquid/localrpg/pkg/harness"
	"github.com/darkliquid/localrpg/pkg/provider"
	"github.com/darkliquid/localrpg/pkg/telemetry"
	"google.golang.org/genai"
)

// ClientConfig is one Gemini embedding configuration: the API key, the model,
// and the requested vector width.
type ClientConfig struct {
	APIKey     string `json:"api_key"`
	Model      string `json:"model"`
	Dimensions int    `json:"dimensions,omitempty"`
}

// Client calls Google's Gemini embedding model for the campaign index. It builds
// its API client for each call rather than holding one.
type Client struct {
	apiKey     string
	model      string
	dimensions int
	baseURL    string
	httpClient *http.Client

	mu        sync.Mutex
	lastUsage harness.Usage
}

// LastUsage reports the token usage of the most recent request, so the caller
// can price and record it. A zero value means nothing was reported.
func (c *Client) LastUsage() harness.Usage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastUsage
}

func init() {
	provider.Register(provider.Registration{
		Descriptor: provider.Descriptor{
			ID:          string(provider.KeyEmbeddingGemini),
			Family:      provider.FamilyEmbedding,
			Label:       "Google Gemini Embeddings",
			Description: "Vector embeddings via Google GenAI v1 embedding API (gemini-embedding-001)",
			Source:      "gemini",
			Tier:        provider.TierCloud,
			Features:    []provider.Feature{provider.FeatureKeyRequired},
			Presets: []provider.Preset{
				{ID: "gemini", Order: 1, Label: "Google Gemini",
					Description: "Gemini embeddings through the Google GenAI API. Uses the shared Gemini key from the Providers tab.",
					Config: map[string]any{
						"type": "gemini", "model": "gemini-embedding-001",
					}},
			},
		},
		Build: func(ctx context.Context, raw []byte) (any, error) {
			var cfg ClientConfig
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &cfg); err != nil {
					return nil, err
				}
			}
			return NewClient(cfg), nil
		},
	})
}

// NewClient builds a client from the configuration, defaulting the model to
// gemini-embedding-001 and the vector width to 768.
func NewClient(cfg ClientConfig) *Client {
	model := cfg.Model
	if model == "" {
		model = "gemini-embedding-001"
	}
	dims := cfg.Dimensions
	if dims <= 0 {
		dims = 768
	}
	return &Client{
		apiKey:     cfg.APIKey,
		model:      model,
		dimensions: dims,
	}
}

// ID is the fixed provider id, "gemini-embedding".
func (c *Client) ID() string {
	return "gemini-embedding"
}

// Dimensions is the vector width, which the index stores beside every vector so
// a query is compared in the same space as the documents it searches.
func (c *Client) Dimensions() int {
	return c.dimensions
}

// Embed returns one vector per input text, in the same order. An empty input is
// an empty result rather than a call.
func (c *Client) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	httpClient := c.httpClient
	if httpClient == nil {
		httpClient = &http.Client{Transport: telemetry.HTTPTransport(nil)}
	}
	var httpOpts genai.HTTPOptions
	if c.baseURL != "" {
		httpOpts.BaseURL = c.baseURL
	}
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:      c.apiKey,
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  httpClient,
		HTTPOptions: httpOpts,
	})
	if err != nil {
		return nil, fmt.Errorf("create gemini client: %w", err)
	}

	modelName := c.model
	if !strings.HasPrefix(modelName, "models/") {
		modelName = "models/" + modelName
	}

	contents := make([]*genai.Content, len(texts))
	for i, text := range texts {
		contents[i] = &genai.Content{
			Parts: []*genai.Part{{Text: text}},
		}
	}

	var embedCfg *genai.EmbedContentConfig
	if c.dimensions > 0 {
		embedCfg = &genai.EmbedContentConfig{
			OutputDimensionality: genai.Ptr(int32(c.dimensions)),
		}
	}

	resp, err := client.Models.EmbedContent(ctx, modelName, contents, embedCfg)
	if err != nil {
		return nil, fmt.Errorf("gemini embed content: %w", err)
	}

	result := make([][]float32, len(texts))
	for i, emb := range resp.Embeddings {
		if i < len(result) && emb != nil {
			result[i] = emb.Values
		}
	}

	c.mu.Lock()
	c.lastUsage = embeddingUsage(c.model, resp)
	c.mu.Unlock()
	return result, nil
}

// embeddingUsage maps a response to what the ledger records. Agent Platform
// returns the billable character count embeddings are billed on there; the
// Gemini Developer API returns no usage at all, so only the request is reported
// and the row is marked estimated.
func embeddingUsage(model string, resp *genai.EmbedContentResponse) harness.Usage {
	if resp != nil && resp.Metadata != nil && resp.Metadata.BillableCharacterCount > 0 {
		return harness.Usage{Model: model, Characters: int(resp.Metadata.BillableCharacterCount)}
	}
	return harness.Usage{Model: model, Requests: 1, Estimated: true}
}

var _ embeddings.Provider = (*Client)(nil)
