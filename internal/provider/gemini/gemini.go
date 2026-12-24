package gemini

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"google.golang.org/genai"

	"github.com/WillYii/nano-harness/internal/provider"
)

// Options configures a Gemini Provider client.
type Options struct {
	APIKey       string
	DefaultModel string
	HTTPClient   *http.Client // optional; allows offline httptest verification
	BaseURL      string       // optional; overrides Gemini API endpoint for testing
}

// Client implements provider.Provider using the official Google Gen AI Go SDK.
type Client struct {
	client       *genai.Client
	defaultModel string
}

var _ provider.Provider = (*Client)(nil)

// New constructs a Gemini API client configured with BackendGeminiAPI.
func New(ctx context.Context, opts Options) (*Client, error) {
	apiKey := strings.TrimSpace(opts.APIKey)
	if apiKey == "" {
		return nil, provider.ErrMissingAPIKey
	}

	cfg := &genai.ClientConfig{
		APIKey:  apiKey,
		Backend: genai.BackendGeminiAPI,
	}
	if opts.HTTPClient != nil {
		cfg.HTTPClient = opts.HTTPClient
	}
	if baseURL := strings.TrimSpace(opts.BaseURL); baseURL != "" {
		cfg.HTTPOptions = genai.HTTPOptions{
			BaseURL: baseURL,
		}
	}

	sdkClient, err := genai.NewClient(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("gemini: create client: %w", err)
	}

	return &Client{
		client:       sdkClient,
		defaultModel: strings.TrimSpace(opts.DefaultModel),
	}, nil
}

// Generate executes a single non-streaming Gemini content generation request.
func (c *Client) Generate(ctx context.Context, req provider.Request) (provider.Response, error) {
	if c == nil || c.client == nil {
		return provider.Response{}, fmt.Errorf("%w: gemini client is not initialized", provider.ErrInvalidRequest)
	}

	if err := req.Validate(); err != nil {
		return provider.Response{}, err
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = c.defaultModel
	}
	if model == "" {
		return provider.Response{}, fmt.Errorf("%w: model is required", provider.ErrInvalidRequest)
	}

	contents, config, err := toGenAIRequest(req)
	if err != nil {
		return provider.Response{}, err
	}

	resp, err := c.client.Models.GenerateContent(ctx, model, contents, config)
	if err != nil {
		return provider.Response{}, fmt.Errorf("gemini: generate content: %w", err)
	}

	return fromGenAIResponse(resp, model)
}
