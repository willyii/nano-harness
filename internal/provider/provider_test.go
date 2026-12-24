package provider

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestNewTextMessage(t *testing.T) {
	msg := NewTextMessage(RoleUser, "hello world")
	if msg.Role != RoleUser {
		t.Fatalf("Role = %q, want %q", msg.Role, RoleUser)
	}
	if len(msg.Parts) != 1 {
		t.Fatalf("len(Parts) = %d, want 1", len(msg.Parts))
	}
	if msg.Parts[0].Kind != PartText || msg.Parts[0].Text != "hello world" {
		t.Fatalf("Parts[0] = %+v, want text part", msg.Parts[0])
	}
}

func TestNewToolResultMessage(t *testing.T) {
	r1 := ToolResult{CallID: "call-1", Name: "read_file", Content: map[string]any{"body": "abc"}}
	r2 := ToolResult{CallID: "call-2", Name: "bash", Content: map[string]any{"error": "boom"}, IsError: true}

	msg := NewToolResultMessage(r1, r2)
	if msg.Role != RoleTool {
		t.Fatalf("Role = %q, want %q", msg.Role, RoleTool)
	}
	if len(msg.Parts) != 2 {
		t.Fatalf("len(Parts) = %d, want 2", len(msg.Parts))
	}
	if msg.Parts[0].Kind != PartToolResult || !reflect.DeepEqual(*msg.Parts[0].ToolResult, r1) {
		t.Errorf("Parts[0] = %+v, want %+v", msg.Parts[0], r1)
	}
	if msg.Parts[1].Kind != PartToolResult || !reflect.DeepEqual(*msg.Parts[1].ToolResult, r2) {
		t.Errorf("Parts[1] = %+v, want %+v", msg.Parts[1], r2)
	}
}

func TestMessageAccessors(t *testing.T) {
	call1 := ToolCall{ID: "c1", Name: "search", Args: map[string]any{"q": "go"}}
	call2 := ToolCall{ID: "c2", Name: "read", Args: map[string]any{"path": "main.go"}}

	msg := Message{
		Role: RoleAssistant,
		Parts: []Part{
			{Kind: PartThought, Text: "step 1. "},
			{Kind: PartText, Text: "Hello, "},
			{Kind: PartToolCall, ToolCall: &call1},
			{Kind: PartThought, Text: "step 2."},
			{Kind: PartText, Text: "world!"},
			{Kind: PartToolCall, ToolCall: &call2},
		},
	}

	if got := msg.Text(); got != "Hello, world!" {
		t.Errorf("Text() = %q, want %q", got, "Hello, world!")
	}
	if got := msg.Thoughts(); got != "step 1. step 2." {
		t.Errorf("Thoughts() = %q, want %q", got, "step 1. step 2.")
	}
	wantCalls := []ToolCall{call1, call2}
	if got := msg.ToolCalls(); !reflect.DeepEqual(got, wantCalls) {
		t.Errorf("ToolCalls() = %+v, want %+v", got, wantCalls)
	}
}

func TestRequestValidate(t *testing.T) {
	negTemp := float32(-0.1)
	zeroTemp := float32(0)

	tests := []struct {
		name    string
		req     Request
		wantErr error
	}{
		{
			name: "valid request with all part kinds and tool",
			req: Request{
				Model:        "gemini-2.5-flash",
				SystemPrompt: "Be concise.",
				Temperature:  &zeroTemp,
				MaxTokens:    256,
				Messages: []Message{
					NewTextMessage(RoleUser, "hi"),
					{
						Role: RoleAssistant,
						Parts: []Part{
							{Kind: PartThought, Text: "thinking", ThoughtSignature: []byte{1, 2}},
							{Kind: PartToolCall, ToolCall: &ToolCall{ID: "1", Name: "ping"}},
						},
					},
					NewToolResultMessage(ToolResult{CallID: "1", Name: "ping", Content: map[string]any{"ok": true}}),
				},
				Tools: []ToolDefinition{
					{Name: "ping", Description: "Ping tool", Parameters: map[string]any{"type": "object"}},
				},
			},
		},
		{
			name:    "empty messages",
			req:     Request{},
			wantErr: ErrEmptyMessages,
		},
		{
			name: "negative max tokens",
			req: Request{
				Messages:  []Message{NewTextMessage(RoleUser, "hi")},
				MaxTokens: -1,
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "negative temperature",
			req: Request{
				Messages:    []Message{NewTextMessage(RoleUser, "hi")},
				Temperature: &negTemp,
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "invalid role",
			req: Request{
				Messages: []Message{{Role: Role("system"), Parts: []Part{{Kind: PartText, Text: "hi"}}}},
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "empty message parts",
			req: Request{
				Messages: []Message{{Role: RoleUser}},
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "invalid part kind",
			req: Request{
				Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartKind("image")}}}},
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "tool call part with nil payload",
			req: Request{
				Messages: []Message{{Role: RoleAssistant, Parts: []Part{{Kind: PartToolCall}}}},
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "tool call part with empty name",
			req: Request{
				Messages: []Message{{Role: RoleAssistant, Parts: []Part{{Kind: PartToolCall, ToolCall: &ToolCall{ID: "1"}}}}},
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "tool result part with nil payload",
			req: Request{
				Messages: []Message{{Role: RoleTool, Parts: []Part{{Kind: PartToolResult}}}},
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "tool result part with empty name",
			req: Request{
				Messages: []Message{{Role: RoleTool, Parts: []Part{{Kind: PartToolResult, ToolResult: &ToolResult{CallID: "1"}}}}},
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "text part with unexpected tool call",
			req: Request{
				Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartText, Text: "hi", ToolCall: &ToolCall{Name: "x"}}}}},
			},
			wantErr: ErrInvalidRequest,
		},
		{
			name: "tool definition with empty name",
			req: Request{
				Messages: []Message{NewTextMessage(RoleUser, "hi")},
				Tools:    []ToolDefinition{{Description: "missing name"}},
			},
			wantErr: ErrInvalidRequest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate()
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("Validate() unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Validate() error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestJSONRoundTrip(t *testing.T) {
	temp := float32(0.25)
	sig := []byte{0xde, 0xad, 0xbe, 0xef}

	req := Request{
		Model:        "gemini-2.5-flash",
		SystemPrompt: "You are a concise assistant.",
		Messages: []Message{
			NewTextMessage(RoleUser, "List files"),
			{
				Role: RoleAssistant,
				Parts: []Part{
					{
						Kind:             PartThought,
						Text:             "Checking directory contents.",
						ThoughtSignature: sig,
					},
					{
						Kind: PartToolCall,
						ToolCall: &ToolCall{
							ID:   "call-1",
							Name: "list_dir",
							Args: map[string]any{"path": "."},
						},
						ThoughtSignature: sig,
					},
				},
			},
			NewToolResultMessage(ToolResult{
				CallID:  "call-1",
				Name:    "list_dir",
				Content: map[string]any{"entries": []any{"go.mod", "README.md"}},
				IsError: false,
			}),
		},
		Tools: []ToolDefinition{
			{
				Name:        "list_dir",
				Description: "Lists directory entries",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string"},
					},
				},
			},
		},
		Temperature: &temp,
		MaxTokens:   1024,
	}

	reqBytes, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("json.Marshal(Request): %v", err)
	}
	reqJSON := string(reqBytes)
	wantSigB64 := base64.StdEncoding.EncodeToString(sig)
	for _, snippet := range []string{
		`"system_prompt":`,
		`"thought_signature":"` + wantSigB64 + `"`,
		`"tool_call":`,
		`"tool_result":`,
		`"call_id":"call-1"`,
		`"max_tokens":1024`,
	} {
		if !strings.Contains(reqJSON, snippet) {
			t.Errorf("marshaled Request missing %s:\n%s", snippet, reqJSON)
		}
	}

	var gotReq Request
	if err := json.Unmarshal(reqBytes, &gotReq); err != nil {
		t.Fatalf("json.Unmarshal(Request): %v", err)
	}
	if !reflect.DeepEqual(gotReq, req) {
		t.Fatalf("Request round-trip mismatch:\ngot:  %+v\nwant: %+v", gotReq, req)
	}
	if !bytes.Equal(gotReq.Messages[1].Parts[0].ThoughtSignature, sig) {
		t.Fatalf("ThoughtSignature mismatch: got %x, want %x", gotReq.Messages[1].Parts[0].ThoughtSignature, sig)
	}

	resp := Response{
		Message: Message{
			Role: RoleAssistant,
			Parts: []Part{
				{Kind: PartThought, Text: "Done listing.", ThoughtSignature: sig},
				{Kind: PartText, Text: "Found go.mod and README.md."},
			},
		},
		StopReason: StopReasonEndTurn,
		Usage: Usage{
			InputTokens:   120,
			OutputTokens:  25,
			ThoughtTokens: 15,
			TotalTokens:   160,
		},
		Model: "gemini-2.5-flash",
	}

	respBytes, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("json.Marshal(Response): %v", err)
	}
	respJSON := string(respBytes)
	for _, snippet := range []string{
		`"stop_reason":"end_turn"`,
		`"input_tokens":120`,
		`"output_tokens":25`,
		`"thought_tokens":15`,
		`"total_tokens":160`,
	} {
		if !strings.Contains(respJSON, snippet) {
			t.Errorf("marshaled Response missing %s:\n%s", snippet, respJSON)
		}
	}

	var gotResp Response
	if err := json.Unmarshal(respBytes, &gotResp); err != nil {
		t.Fatalf("json.Unmarshal(Response): %v", err)
	}
	if !reflect.DeepEqual(gotResp, resp) {
		t.Fatalf("Response round-trip mismatch:\ngot:  %+v\nwant: %+v", gotResp, resp)
	}
}
