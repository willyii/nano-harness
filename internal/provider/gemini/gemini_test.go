package gemini

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/WillYii/nano-harness/internal/provider"
)

func TestNewMissingAPIKey(t *testing.T) {
	for _, key := range []string{"", "   "} {
		_, err := New(context.Background(), Options{APIKey: key, DefaultModel: "gemini-3.5-flash-lite"})
		if !errors.Is(err, provider.ErrMissingAPIKey) {
			t.Fatalf("New(APIKey=%q) error = %v, want %v", key, err, provider.ErrMissingAPIKey)
		}
	}
}

func TestToGenAIRequest(t *testing.T) {
	temp := float32(0.25)
	sigThought := []byte{0x01, 0x02, 0x03}
	sigCall := []byte{0x04, 0x05}
	toolParams := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string"},
		},
		"required": []string{"path"},
	}
	okResultContent := map[string]any{"output": "file contents"}
	errResultContent := map[string]any{"error": "permission denied"}

	req := provider.Request{
		SystemPrompt: "Be brief and accurate.",
		Temperature:  &temp,
		MaxTokens:    512,
		Tools: []provider.ToolDefinition{
			{
				Name:        "read_file",
				Description: "Reads a UTF-8 file",
				Parameters:  toolParams,
			},
			{
				Name:        "noop",
				Description: "No parameters",
			},
		},
		Messages: []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "Read main.go"),
			{
				Role: provider.RoleAssistant,
				Parts: []provider.Part{
					{
						Kind:             provider.PartThought,
						Text:             "Need to inspect main.go",
						ThoughtSignature: sigThought,
					},
					{
						Kind: provider.PartText,
						Text: "Calling read_file.",
					},
					{
						Kind: provider.PartToolCall,
						ToolCall: &provider.ToolCall{
							ID:   "call-1",
							Name: "read_file",
							Args: map[string]any{"path": "main.go"},
						},
						ThoughtSignature: sigCall,
					},
				},
			},
			provider.NewToolResultMessage(
				provider.ToolResult{
					CallID:  "call-1",
					Name:    "read_file",
					Content: okResultContent,
				},
				provider.ToolResult{
					CallID:  "call-2",
					Name:    "read_file",
					Content: errResultContent,
					IsError: true,
				},
			),
		},
	}

	contents, cfg, err := toGenAIRequest(req)
	if err != nil {
		t.Fatalf("toGenAIRequest() unexpected error: %v", err)
	}

	// Mutate caller inputs after conversion to verify defensive copies.
	sigThought[0] = 0xFF
	sigCall[0] = 0xEE
	okResultContent["mutated"] = true
	errResultContent["mutated"] = true

	if cfg.SystemInstruction == nil || len(cfg.SystemInstruction.Parts) != 1 || cfg.SystemInstruction.Parts[0].Text != "Be brief and accurate." {
		t.Fatalf("SystemInstruction = %+v, want system prompt part", cfg.SystemInstruction)
	}
	if cfg.Temperature == nil || *cfg.Temperature != 0.25 {
		t.Fatalf("Temperature = %v, want 0.25", cfg.Temperature)
	}
	if cfg.MaxOutputTokens != 512 {
		t.Fatalf("MaxOutputTokens = %d, want 512", cfg.MaxOutputTokens)
	}
	if len(cfg.Tools) != 1 || len(cfg.Tools[0].FunctionDeclarations) != 2 {
		t.Fatalf("Tools = %+v, want 1 tool with 2 declarations", cfg.Tools)
	}
	decl0 := cfg.Tools[0].FunctionDeclarations[0]
	if decl0.Name != "read_file" || decl0.Description != "Reads a UTF-8 file" {
		t.Errorf("decl0 = %+v, unexpected metadata", decl0)
	}
	if !reflect.DeepEqual(decl0.ParametersJsonSchema, toolParams) {
		t.Errorf("decl0.ParametersJsonSchema = %#v, want %#v", decl0.ParametersJsonSchema, toolParams)
	}
	if cfg.Tools[0].FunctionDeclarations[1].ParametersJsonSchema != nil {
		t.Errorf("decl1.ParametersJsonSchema = %#v, want nil", cfg.Tools[0].FunctionDeclarations[1].ParametersJsonSchema)
	}

	if len(contents) != 3 {
		t.Fatalf("len(contents) = %d, want 3", len(contents))
	}
	if contents[0].Role != genai.RoleUser || contents[1].Role != genai.RoleModel || contents[2].Role != genai.RoleUser {
		t.Fatalf("roles = [%q, %q, %q], want [user, model, user]", contents[0].Role, contents[1].Role, contents[2].Role)
	}

	assistantParts := contents[1].Parts
	if len(assistantParts) != 3 {
		t.Fatalf("len(assistantParts) = %d, want 3", len(assistantParts))
	}
	if !assistantParts[0].Thought || assistantParts[0].Text != "Need to inspect main.go" {
		t.Errorf("assistantParts[0] = %+v, want thought part", assistantParts[0])
	}
	if !bytes.Equal(assistantParts[0].ThoughtSignature, []byte{0x01, 0x02, 0x03}) {
		t.Errorf("assistantParts[0].ThoughtSignature = %v, want defensive copy [1 2 3]", assistantParts[0].ThoughtSignature)
	}
	if assistantParts[1].Thought || assistantParts[1].Text != "Calling read_file." {
		t.Errorf("assistantParts[1] = %+v, want text part", assistantParts[1])
	}
	if assistantParts[2].FunctionCall == nil || assistantParts[2].FunctionCall.ID != "call-1" || assistantParts[2].FunctionCall.Name != "read_file" {
		t.Errorf("assistantParts[2].FunctionCall = %+v, want call-1/read_file", assistantParts[2].FunctionCall)
	}
	if !bytes.Equal(assistantParts[2].ThoughtSignature, []byte{0x04, 0x05}) {
		t.Errorf("assistantParts[2].ThoughtSignature = %v, want defensive copy [4 5]", assistantParts[2].ThoughtSignature)
	}

	toolParts := contents[2].Parts
	if len(toolParts) != 2 {
		t.Fatalf("len(toolParts) = %d, want 2", len(toolParts))
	}
	if toolParts[0].FunctionResponse == nil || toolParts[0].FunctionResponse.ID != "call-1" {
		t.Fatalf("toolParts[0] = %+v, want function response for call-1", toolParts[0])
	}
	if !reflect.DeepEqual(toolParts[0].FunctionResponse.Response, map[string]any{"output": "file contents"}) {
		t.Errorf("toolParts[0].Response = %#v, want non-mutated copy", toolParts[0].FunctionResponse.Response)
	}
	wantErrPayload := map[string]any{"error": "permission denied", "is_error": true}
	if !reflect.DeepEqual(toolParts[1].FunctionResponse.Response, wantErrPayload) {
		t.Errorf("toolParts[1].Response = %#v, want %#v", toolParts[1].FunctionResponse.Response, wantErrPayload)
	}
	if _, leaked := errResultContent["is_error"]; leaked {
		t.Errorf("caller errResultContent map was mutated with is_error")
	}
}

func TestFromGenAIResponse(t *testing.T) {
	sig1 := []byte("sig-thought")
	sig2 := []byte("sig-call")
	sig3 := []byte("sig-only")

	rawResp := &genai.GenerateContentResponse{
		ModelVersion: "gemini-3.5-flash-lite-001",
		Candidates: []*genai.Candidate{
			{
				FinishReason: genai.FinishReasonStop,
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						{Text: "reasoning", Thought: true, ThoughtSignature: sig1},
						{Text: "answer"},
						{
							FunctionCall: &genai.FunctionCall{
								ID:   "fc-1",
								Name: "lookup",
								Args: map[string]any{"k": "v"},
							},
							ThoughtSignature: sig2,
						},
						{ThoughtSignature: sig3},
					},
				},
			},
		},
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount:     10,
			CandidatesTokenCount: 20,
			ThoughtsTokenCount:   7,
			TotalTokenCount:      37,
		},
	}

	got, err := fromGenAIResponse(rawResp, "fallback-model")
	if err != nil {
		t.Fatalf("fromGenAIResponse() unexpected error: %v", err)
	}

	// Mutate raw response signatures to verify defensive cloning.
	sig1[0] = 'X'
	sig2[0] = 'Y'
	sig3[0] = 'Z'

	if got.Model != "gemini-3.5-flash-lite-001" {
		t.Errorf("Model = %q, want gemini-3.5-flash-lite-001", got.Model)
	}
	if got.StopReason != provider.StopReasonToolCalls {
		t.Errorf("StopReason = %q, want %q (tool call overrides FinishReasonStop)", got.StopReason, provider.StopReasonToolCalls)
	}
	wantUsage := provider.Usage{InputTokens: 10, OutputTokens: 20, ThoughtTokens: 7, TotalTokens: 37}
	if got.Usage != wantUsage {
		t.Errorf("Usage = %+v, want %+v", got.Usage, wantUsage)
	}
	if got.Message.Role != provider.RoleAssistant {
		t.Errorf("Message.Role = %q, want %q", got.Message.Role, provider.RoleAssistant)
	}
	if len(got.Message.Parts) != 4 {
		t.Fatalf("len(Parts) = %d, want 4", len(got.Message.Parts))
	}
	if got.Message.Parts[0].Kind != provider.PartThought || got.Message.Parts[0].Text != "reasoning" || string(got.Message.Parts[0].ThoughtSignature) != "sig-thought" {
		t.Errorf("Parts[0] = %+v, unexpected thought part", got.Message.Parts[0])
	}
	if got.Message.Parts[1].Kind != provider.PartText || got.Message.Parts[1].Text != "answer" {
		t.Errorf("Parts[1] = %+v, unexpected text part", got.Message.Parts[1])
	}
	if got.Message.Parts[2].Kind != provider.PartToolCall || got.Message.Parts[2].ToolCall == nil || got.Message.Parts[2].ToolCall.Name != "lookup" || string(got.Message.Parts[2].ThoughtSignature) != "sig-call" {
		t.Errorf("Parts[2] = %+v, unexpected tool call part", got.Message.Parts[2])
	}
	if got.Message.Parts[3].Kind != provider.PartText || string(got.Message.Parts[3].ThoughtSignature) != "sig-only" {
		t.Errorf("Parts[3] = %+v, unexpected signature-only part", got.Message.Parts[3])
	}
}

func TestFromGenAIResponseStopReasonsAndEdgeCases(t *testing.T) {
	tests := []struct {
		name       string
		reason     genai.FinishReason
		hasCall    bool
		wantReason provider.StopReason
	}{
		{name: "stop", reason: genai.FinishReasonStop, wantReason: provider.StopReasonEndTurn},
		{name: "stop with tool call", reason: genai.FinishReasonStop, hasCall: true, wantReason: provider.StopReasonToolCalls},
		{name: "max tokens", reason: genai.FinishReasonMaxTokens, wantReason: provider.StopReasonMaxTokens},
		{name: "safety", reason: genai.FinishReasonSafety, wantReason: provider.StopReasonSafety},
		{name: "recitation", reason: genai.FinishReasonRecitation, wantReason: provider.StopReasonSafety},
		{name: "blocklist", reason: genai.FinishReasonBlocklist, wantReason: provider.StopReasonSafety},
		{name: "prohibited content", reason: genai.FinishReasonProhibitedContent, wantReason: provider.StopReasonSafety},
		{name: "spii", reason: genai.FinishReasonSPII, wantReason: provider.StopReasonSafety},
		{name: "unknown", reason: genai.FinishReasonOther, wantReason: provider.StopReasonUnknown},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			parts := []*genai.Part{{Text: "ok"}}
			if tc.hasCall {
				parts = append(parts, &genai.Part{FunctionCall: &genai.FunctionCall{Name: "tool"}})
			}
			resp, err := fromGenAIResponse(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{
					{
						FinishReason: tc.reason,
						Content:      &genai.Content{Parts: parts},
					},
				},
			}, "requested-model")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.StopReason != tc.wantReason {
				t.Errorf("StopReason = %q, want %q", resp.StopReason, tc.wantReason)
			}
			if resp.Model != "requested-model" {
				t.Errorf("Model = %q, want requested-model", resp.Model)
			}
		})
	}

	t.Run("nil response", func(t *testing.T) {
		if _, err := fromGenAIResponse(nil, "m"); err == nil {
			t.Fatal("expected error for nil response")
		}
	})

	t.Run("empty candidates with block reason", func(t *testing.T) {
		_, err := fromGenAIResponse(&genai.GenerateContentResponse{
			PromptFeedback: &genai.GenerateContentResponsePromptFeedback{
				BlockReason: genai.BlockedReasonSafety,
			},
		}, "m")
		if err == nil || !strings.Contains(err.Error(), "SAFETY") {
			t.Fatalf("error = %v, want error mentioning SAFETY", err)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// newTestHTTPClient dispatches HTTP requests directly to an http.Handler via
// httptest.NewRecorder so round-trip tests stay 100% offline without opening
// loopback TCP sockets.
func newTestHTTPClient(handler http.Handler) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			res := rec.Result()
			res.Request = req
			return res, nil
		}),
	}
}

func TestClientGenerateValidationBeforeNetwork(t *testing.T) {
	called := false
	httpClient := newTestHTTPClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusInternalServerError)
	}))

	client, err := New(context.Background(), Options{
		APIKey:     "test-api-key",
		HTTPClient: httpClient,
		BaseURL:    "https://gemini.test",
	})
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}

	if _, err := client.Generate(context.Background(), provider.Request{}); !errors.Is(err, provider.ErrEmptyMessages) {
		t.Errorf("empty messages error = %v, want %v", err, provider.ErrEmptyMessages)
	}

	if _, err := client.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")},
	}); !errors.Is(err, provider.ErrInvalidRequest) {
		t.Errorf("missing model error = %v, want %v", err, provider.ErrInvalidRequest)
	}

	if _, err := client.Generate(context.Background(), provider.Request{
		Model: "gemini-3.5-flash-lite",
		Messages: []provider.Message{
			{Role: provider.RoleAssistant, Parts: []provider.Part{{Kind: provider.PartToolCall}}},
		},
	}); !errors.Is(err, provider.ErrInvalidRequest) {
		t.Errorf("invalid part error = %v, want %v", err, provider.ErrInvalidRequest)
	}

	if called {
		t.Fatalf("expected no HTTP calls on invalid requests")
	}
}

func TestClientGenerateHTTPTestRoundTrip(t *testing.T) {
	thoughtSig := []byte("opaque-thought-sig-1")
	callSig := []byte("opaque-call-sig-2")
	thoughtSigB64 := base64.StdEncoding.EncodeToString(thoughtSig)
	callSigB64 := base64.StdEncoding.EncodeToString(callSig)

	var (
		mu       sync.Mutex
		requests []struct {
			url    string
			path   string
			apiKey string
			body   map[string]any
		}
		turn int
	)

	httpClient := newTestHTTPClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		mu.Lock()
		turn++
		curTurn := turn
		requests = append(requests, struct {
			url    string
			path   string
			apiKey string
			body   map[string]any
		}{
			url:    r.URL.String(),
			path:   r.URL.Path,
			apiKey: r.Header.Get("x-goog-api-key"),
			body:   body,
		})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch curTurn {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"modelVersion": "gemini-3.5-flash-lite",
				"candidates": []map[string]any{
					{
						"finishReason": "STOP",
						"content": map[string]any{
							"role": "model",
							"parts": []map[string]any{
								{
									"text":             "Let me look up the weather.",
									"thought":          true,
									"thoughtSignature": thoughtSigB64,
								},
								{
									"functionCall": map[string]any{
										"id":   "call-weather-1",
										"name": "get_weather",
										"args": map[string]any{"city": "Tokyo"},
									},
									"thoughtSignature": callSigB64,
								},
							},
						},
					},
				},
				"usageMetadata": map[string]any{
					"promptTokenCount":     21,
					"candidatesTokenCount": 14,
					"thoughtsTokenCount":   9,
					"totalTokenCount":      44,
				},
			})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"modelVersion": "gemini-custom-override",
				"candidates": []map[string]any{
					{
						"finishReason": "STOP",
						"content": map[string]any{
							"role": "model",
							"parts": []map[string]any{
								{"text": "The weather tool returned an error."},
							},
						},
					},
				},
				"usageMetadata": map[string]any{
					"promptTokenCount":     40,
					"candidatesTokenCount": 8,
					"totalTokenCount":      48,
				},
			})
		default:
			http.Error(w, "unexpected turn", http.StatusInternalServerError)
		}
	}))

	client, err := New(context.Background(), Options{
		APIKey:       "test-api-key",
		DefaultModel: "gemini-3.5-flash-lite",
		HTTPClient:   httpClient,
		BaseURL:      "https://gemini.test",
	})
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}

	temp := float32(0.1)
	turn1Req := provider.Request{
		SystemPrompt: "Use tools when needed.",
		Temperature:  &temp,
		MaxTokens:    128,
		Tools: []provider.ToolDefinition{
			{
				Name:        "get_weather",
				Description: "Get current weather for a city",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"city": map[string]any{"type": "string"},
					},
					"required": []string{"city"},
				},
			},
		},
		Messages: []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "What is the weather in Tokyo?"),
		},
	}

	turn1Resp, err := client.Generate(context.Background(), turn1Req)
	if err != nil {
		t.Fatalf("Turn 1 Generate() error: %v", err)
	}

	if turn1Resp.StopReason != provider.StopReasonToolCalls {
		t.Fatalf("Turn 1 StopReason = %q, want %q", turn1Resp.StopReason, provider.StopReasonToolCalls)
	}
	if turn1Resp.Message.Thoughts() != "Let me look up the weather." {
		t.Errorf("Turn 1 Thoughts = %q, want reasoning text", turn1Resp.Message.Thoughts())
	}
	calls := turn1Resp.Message.ToolCalls()
	if len(calls) != 1 || calls[0].Name != "get_weather" || calls[0].ID != "call-weather-1" {
		t.Fatalf("Turn 1 ToolCalls = %+v, want get_weather/call-weather-1", calls)
	}
	if !bytes.Equal(turn1Resp.Message.Parts[0].ThoughtSignature, thoughtSig) {
		t.Errorf("Turn 1 thought signature = %q, want %q", turn1Resp.Message.Parts[0].ThoughtSignature, thoughtSig)
	}
	if !bytes.Equal(turn1Resp.Message.Parts[1].ThoughtSignature, callSig) {
		t.Errorf("Turn 1 call signature = %q, want %q", turn1Resp.Message.Parts[1].ThoughtSignature, callSig)
	}
	wantUsage1 := provider.Usage{InputTokens: 21, OutputTokens: 14, ThoughtTokens: 9, TotalTokens: 44}
	if turn1Resp.Usage != wantUsage1 {
		t.Errorf("Turn 1 Usage = %+v, want %+v", turn1Resp.Usage, wantUsage1)
	}

	// Turn 2: echo assistant message with signatures + tool result (IsError=true) and override model.
	toolContent := map[string]any{"error": "upstream timeout"}
	turn2Req := provider.Request{
		Model:        "gemini-custom-override",
		SystemPrompt: turn1Req.SystemPrompt,
		Tools:        turn1Req.Tools,
		Messages: []provider.Message{
			turn1Req.Messages[0],
			turn1Resp.Message,
			provider.NewToolResultMessage(provider.ToolResult{
				CallID:  calls[0].ID,
				Name:    calls[0].Name,
				Content: toolContent,
				IsError: true,
			}),
		},
	}

	turn2Resp, err := client.Generate(context.Background(), turn2Req)
	if err != nil {
		t.Fatalf("Turn 2 Generate() error: %v", err)
	}
	if turn2Resp.StopReason != provider.StopReasonEndTurn {
		t.Errorf("Turn 2 StopReason = %q, want %q", turn2Resp.StopReason, provider.StopReasonEndTurn)
	}
	if turn2Resp.Message.Text() != "The weather tool returned an error." {
		t.Errorf("Turn 2 Text = %q, unexpected text", turn2Resp.Message.Text())
	}
	if _, mutated := toolContent["is_error"]; mutated {
		t.Errorf("caller toolContent map was mutated")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("captured %d HTTP requests, want 2", len(requests))
	}
	if !strings.HasPrefix(requests[0].url, "https://gemini.test/") {
		t.Errorf("request[0].url = %q, want BaseURL https://gemini.test/", requests[0].url)
	}
	if requests[0].apiKey != "test-api-key" {
		t.Errorf("request[0] x-goog-api-key = %q, want test-api-key", requests[0].apiKey)
	}
	if !strings.Contains(requests[0].path, "models/gemini-3.5-flash-lite:generateContent") {
		t.Errorf("request[0].path = %q, want default model path", requests[0].path)
	}
	if !strings.Contains(requests[1].path, "models/gemini-custom-override:generateContent") {
		t.Errorf("request[1].path = %q, want override model path", requests[1].path)
	}

	// Verify Turn 1 wire JSON included systemInstruction, tools, and generationConfig.
	sysInstr, ok := requests[0].body["systemInstruction"].(map[string]any)
	if !ok {
		t.Fatalf("Turn 1 missing systemInstruction: %#v", requests[0].body)
	}
	sysParts := sysInstr["parts"].([]any)
	if sysParts[0].(map[string]any)["text"] != "Use tools when needed." {
		t.Errorf("Turn 1 systemInstruction text = %v, want system prompt", sysParts[0])
	}
	wireTools, ok := requests[0].body["tools"].([]any)
	if !ok || len(wireTools) != 1 {
		t.Fatalf("Turn 1 wire tools = %#v, want 1 tool", requests[0].body["tools"])
	}
	fnDecls := wireTools[0].(map[string]any)["functionDeclarations"].([]any)
	if fnDecls[0].(map[string]any)["name"] != "get_weather" {
		t.Errorf("Turn 1 functionDeclaration[0] = %#v, want get_weather", fnDecls[0])
	}

	// Verify Turn 2 wire JSON echoed ThoughtSignatures and FunctionResponse payload.
	wireContents, ok := requests[1].body["contents"].([]any)
	if !ok || len(wireContents) != 3 {
		t.Fatalf("Turn 2 wire contents = %#v, want 3 messages", requests[1].body["contents"])
	}
	modelMsg := wireContents[1].(map[string]any)
	if modelMsg["role"] != "model" {
		t.Errorf("Turn 2 contents[1].role = %v, want model", modelMsg["role"])
	}
	modelParts := modelMsg["parts"].([]any)
	if modelParts[0].(map[string]any)["thoughtSignature"] != thoughtSigB64 {
		t.Errorf("Turn 2 echoed thoughtSignature[0] = %v, want %q", modelParts[0].(map[string]any)["thoughtSignature"], thoughtSigB64)
	}
	if modelParts[1].(map[string]any)["thoughtSignature"] != callSigB64 {
		t.Errorf("Turn 2 echoed thoughtSignature[1] = %v, want %q", modelParts[1].(map[string]any)["thoughtSignature"], callSigB64)
	}

	toolMsg := wireContents[2].(map[string]any)
	if toolMsg["role"] != "user" {
		t.Errorf("Turn 2 contents[2].role = %v, want user", toolMsg["role"])
	}
	toolPart := toolMsg["parts"].([]any)[0].(map[string]any)
	fnResp := toolPart["functionResponse"].(map[string]any)
	respPayload := fnResp["response"].(map[string]any)
	if respPayload["error"] != "upstream timeout" || respPayload["is_error"] != true {
		t.Errorf("Turn 2 functionResponse.response = %#v, want error + is_error=true", respPayload)
	}
}

func TestClientGenerateContextCancellation(t *testing.T) {
	httpClient := newTestHTTPClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	client, err := New(context.Background(), Options{
		APIKey:       "test-api-key",
		DefaultModel: "gemini-3.5-flash-lite",
		HTTPClient:   httpClient,
		BaseURL:      "https://gemini.test",
	})
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = client.Generate(ctx, provider.Request{
		Messages: []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")},
	})
	if err == nil {
		t.Fatal("expected error for cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

func TestClientGenerateLive(t *testing.T) {
	if os.Getenv("RUN_LIVE_TESTS") != "1" {
		t.Skip("skipping live Gemini test (set RUN_LIVE_TESTS=1 and GEMINI_API_KEY to enable)")
	}
	apiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	if apiKey == "" {
		t.Skip("skipping live Gemini test (GEMINI_API_KEY is not set)")
	}

	model := strings.TrimSpace(os.Getenv("GEMINI_MODEL"))
	if model == "" {
		model = "gemini-3.5-flash-lite"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client, err := New(ctx, Options{
		APIKey:       apiKey,
		DefaultModel: model,
	})
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}

	resp, err := client.Generate(ctx, provider.Request{
		Messages: []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "Reply with the single word: pong"),
		},
	})
	if err != nil {
		t.Fatalf("Generate() error: %v", err)
	}
	if strings.TrimSpace(resp.Message.Text()) == "" {
		t.Fatalf("expected non-empty text response, got %+v", resp)
	}
}
