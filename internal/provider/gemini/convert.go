package gemini

import (
	"errors"
	"fmt"

	"google.golang.org/genai"

	"github.com/WillYii/nano-harness/internal/provider"
)

func toGenAIRequest(req provider.Request) ([]*genai.Content, *genai.GenerateContentConfig, error) {
	contents := make([]*genai.Content, 0, len(req.Messages))
	for i, msg := range req.Messages {
		role, err := toGenAIRole(msg.Role)
		if err != nil {
			return nil, nil, fmt.Errorf("message %d: %w", i, err)
		}

		parts := make([]*genai.Part, 0, len(msg.Parts))
		for j, p := range msg.Parts {
			gp, err := toGenAIPart(p)
			if err != nil {
				return nil, nil, fmt.Errorf("message %d part %d: %w", i, j, err)
			}
			parts = append(parts, gp)
		}

		contents = append(contents, &genai.Content{
			Role:  role,
			Parts: parts,
		})
	}

	cfg := &genai.GenerateContentConfig{}
	if req.SystemPrompt != "" {
		cfg.SystemInstruction = &genai.Content{
			Parts: []*genai.Part{
				{Text: req.SystemPrompt},
			},
		}
	}

	if len(req.Tools) > 0 {
		decls := make([]*genai.FunctionDeclaration, 0, len(req.Tools))
		for _, tool := range req.Tools {
			decl := &genai.FunctionDeclaration{
				Name:        tool.Name,
				Description: tool.Description,
			}
			if tool.Parameters != nil {
				decl.ParametersJsonSchema = cloneAnyMap(tool.Parameters)
			}
			decls = append(decls, decl)
		}
		cfg.Tools = []*genai.Tool{
			{FunctionDeclarations: decls},
		}
	}

	if req.Temperature != nil {
		temp := *req.Temperature
		cfg.Temperature = &temp
	}

	if req.MaxTokens > 0 {
		cfg.MaxOutputTokens = req.MaxTokens
	}

	return contents, cfg, nil
}

func toGenAIRole(role provider.Role) (string, error) {
	switch role {
	case provider.RoleUser, provider.RoleTool:
		return genai.RoleUser, nil
	case provider.RoleAssistant:
		return genai.RoleModel, nil
	default:
		return "", fmt.Errorf("%w: unsupported role %q", provider.ErrInvalidRequest, role)
	}
}

func toGenAIPart(p provider.Part) (*genai.Part, error) {
	sig := cloneBytes(p.ThoughtSignature)

	switch p.Kind {
	case provider.PartText:
		return &genai.Part{
			Text:             p.Text,
			ThoughtSignature: sig,
		}, nil
	case provider.PartThought:
		return &genai.Part{
			Text:             p.Text,
			Thought:          true,
			ThoughtSignature: sig,
		}, nil
	case provider.PartToolCall:
		if p.ToolCall == nil {
			return nil, fmt.Errorf("%w: tool call part missing payload", provider.ErrInvalidRequest)
		}
		return &genai.Part{
			FunctionCall: &genai.FunctionCall{
				ID:   p.ToolCall.ID,
				Name: p.ToolCall.Name,
				Args: cloneAnyMap(p.ToolCall.Args),
			},
			ThoughtSignature: sig,
		}, nil
	case provider.PartToolResult:
		if p.ToolResult == nil {
			return nil, fmt.Errorf("%w: tool result part missing payload", provider.ErrInvalidRequest)
		}
		return &genai.Part{
			FunctionResponse: &genai.FunctionResponse{
				ID:       p.ToolResult.CallID,
				Name:     p.ToolResult.Name,
				Response: buildFunctionResponsePayload(p.ToolResult),
			},
			ThoughtSignature: sig,
		}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported part kind %q", provider.ErrInvalidRequest, p.Kind)
	}
}

func fromGenAIResponse(resp *genai.GenerateContentResponse, requestedModel string) (provider.Response, error) {
	if resp == nil {
		return provider.Response{}, errors.New("gemini: empty response")
	}
	if len(resp.Candidates) == 0 || resp.Candidates[0] == nil {
		if resp.PromptFeedback != nil && resp.PromptFeedback.BlockReason != "" {
			return provider.Response{}, fmt.Errorf("gemini: response contained no candidates (prompt blocked: %s)", resp.PromptFeedback.BlockReason)
		}
		return provider.Response{}, errors.New("gemini: response contained no candidates")
	}

	cand := resp.Candidates[0]
	var parts []provider.Part
	hasToolCall := false

	if cand.Content != nil {
		parts = make([]provider.Part, 0, len(cand.Content.Parts))
		for _, gp := range cand.Content.Parts {
			if gp == nil {
				continue
			}

			sig := cloneBytes(gp.ThoughtSignature)
			switch {
			case gp.FunctionCall != nil:
				hasToolCall = true
				parts = append(parts, provider.Part{
					Kind: provider.PartToolCall,
					ToolCall: &provider.ToolCall{
						ID:   gp.FunctionCall.ID,
						Name: gp.FunctionCall.Name,
						Args: cloneAnyMap(gp.FunctionCall.Args),
					},
					ThoughtSignature: sig,
				})
			case gp.Thought:
				parts = append(parts, provider.Part{
					Kind:             provider.PartThought,
					Text:             gp.Text,
					ThoughtSignature: sig,
				})
			case gp.Text != "" || len(sig) > 0:
				parts = append(parts, provider.Part{
					Kind:             provider.PartText,
					Text:             gp.Text,
					ThoughtSignature: sig,
				})
			}
		}
	}

	var usage provider.Usage
	if resp.UsageMetadata != nil {
		usage = provider.Usage{
			InputTokens:   resp.UsageMetadata.PromptTokenCount,
			OutputTokens:  resp.UsageMetadata.CandidatesTokenCount,
			ThoughtTokens: resp.UsageMetadata.ThoughtsTokenCount,
			TotalTokens:   resp.UsageMetadata.TotalTokenCount,
		}
	}

	model := resp.ModelVersion
	if model == "" {
		model = requestedModel
	}

	return provider.Response{
		Message: provider.Message{
			Role:  provider.RoleAssistant,
			Parts: parts,
		},
		StopReason: mapFinishReason(cand.FinishReason, hasToolCall),
		Usage:      usage,
		Model:      model,
	}, nil
}

func mapFinishReason(reason genai.FinishReason, hasToolCall bool) provider.StopReason {
	if hasToolCall {
		return provider.StopReasonToolCalls
	}

	switch reason {
	case genai.FinishReasonStop:
		return provider.StopReasonEndTurn
	case genai.FinishReasonMaxTokens:
		return provider.StopReasonMaxTokens
	case genai.FinishReasonSafety,
		genai.FinishReasonRecitation,
		genai.FinishReasonBlocklist,
		genai.FinishReasonProhibitedContent,
		genai.FinishReasonSPII,
		genai.FinishReasonImageSafety:
		return provider.StopReasonSafety
	default:
		return provider.StopReasonUnknown
	}
}

func buildFunctionResponsePayload(tr *provider.ToolResult) map[string]any {
	payload := make(map[string]any, len(tr.Content)+1)
	for k, v := range tr.Content {
		payload[k] = v
	}
	if tr.IsError {
		payload["is_error"] = true
	}
	return payload
}

func cloneAnyMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func cloneBytes(src []byte) []byte {
	if len(src) == 0 {
		return nil
	}
	dst := make([]byte, len(src))
	copy(dst, src)
	return dst
}
