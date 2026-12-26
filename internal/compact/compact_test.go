package compact

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
)

func TestEstimateTokens(t *testing.T) {
	msg := provider.NewTextMessage(provider.RoleUser, "hello world")
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := (len(raw) + 2) / 3
	if got := EstimateMessageTokens(msg); got != want {
		t.Errorf("EstimateMessageTokens = %d, want %d (bytes=%d)", got, want, len(raw))
	}

	// Empty message still floors at 1.
	if got := EstimateMessageTokens(provider.Message{}); got < 1 {
		t.Errorf("EstimateMessageTokens(empty) = %d, want >= 1", got)
	}

	// Empty slice sums to 0.
	if got := EstimateMessagesTokens(nil); got != 0 {
		t.Errorf("EstimateMessagesTokens(nil) = %d, want 0", got)
	}

	stored := []store.StoredMessage{{ID: 1, Message: msg}, {ID: 2, Message: msg}}
	if got := EstimateStoredMessagesTokens(stored); got != 2*want {
		t.Errorf("EstimateStoredMessagesTokens = %d, want %d", got, 2*want)
	}
}

func TestFindCutBoundaryBasicAndShortSessions(t *testing.T) {
	// Empty session.
	if id, ok := FindCutBoundary(nil, 4); ok || id != 0 {
		t.Fatalf("empty session: got (%d, %v), want (0, false)", id, ok)
	}

	// 4 user turns with keepTurns=4 -> too short.
	var msgs []store.StoredMessage
	for i := 1; i <= 4; i++ {
		msgs = append(msgs,
			store.StoredMessage{ID: int64(2*i - 1), Message: provider.NewTextMessage(provider.RoleUser, "u")},
			store.StoredMessage{ID: int64(2 * i), Message: provider.NewTextMessage(provider.RoleAssistant, "a")},
		)
	}
	if id, ok := FindCutBoundary(msgs, 4); ok || id != 0 {
		t.Fatalf("4 turns with keepTurns=4: got (%d, %v), want (0, false)", id, ok)
	}

	// Add 5th turn -> cut should be after turn 1's assistant message (ID=2).
	msgs = append(msgs,
		store.StoredMessage{ID: 9, Message: provider.NewTextMessage(provider.RoleUser, "u5")},
		store.StoredMessage{ID: 10, Message: provider.NewTextMessage(provider.RoleAssistant, "a5")},
	)
	id, ok := FindCutBoundary(msgs, 4)
	if !ok || id != 2 {
		t.Fatalf("5 turns with keepTurns=4: got (%d, %v), want (2, true)", id, ok)
	}

	// keepTurns=1 -> cut should be after turn 4's assistant message (ID=8).
	id, ok = FindCutBoundary(msgs, 1)
	if !ok || id != 8 {
		t.Fatalf("5 turns with keepTurns=1: got (%d, %v), want (8, true)", id, ok)
	}

	// keepTurns=0 -> cut at the very last message (ID=10).
	id, ok = FindCutBoundary(msgs, 0)
	if !ok || id != 10 {
		t.Fatalf("5 turns with keepTurns=0: got (%d, %v), want (10, true)", id, ok)
	}
}

func TestFindCutBoundaryProtocolInvariants(t *testing.T) {
	toolCallMsg := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Kind: provider.PartThought, Text: "let me read", ThoughtSignature: []byte{0xde, 0xad}},
			{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c1", Name: "read_file"}},
		},
	}
	toolResultMsg := provider.NewToolResultMessage(provider.ToolResult{
		CallID:  "c1",
		Name:    "read_file",
		Content: map[string]any{"content": "ok"},
	})

	t.Run("never splits assistant tool call from tool result", func(t *testing.T) {
		msgs := []store.StoredMessage{
			{ID: 1, Message: provider.NewTextMessage(provider.RoleUser, "turn 1")},
			{ID: 2, Message: toolCallMsg},
			{ID: 3, Message: toolResultMsg},
			{ID: 4, Message: provider.NewTextMessage(provider.RoleAssistant, "done 1")},
			{ID: 5, Message: provider.NewTextMessage(provider.RoleUser, "turn 2")},
			{ID: 6, Message: provider.NewTextMessage(provider.RoleAssistant, "done 2")},
		}
		id, ok := FindCutBoundary(msgs, 1)
		if !ok || id != 4 {
			t.Fatalf("got (%d, %v), want (4, true)", id, ok)
		}
	})

	t.Run("never ends prefix on unanswered tool call", func(t *testing.T) {
		// Synthetic edge case where a tool_call assistant message has no tool result before next user turn.
		msgs := []store.StoredMessage{
			{ID: 1, Message: provider.NewTextMessage(provider.RoleUser, "turn 1")},
			{ID: 2, Message: toolCallMsg},
			{ID: 3, Message: provider.NewTextMessage(provider.RoleUser, "turn 2")},
			{ID: 4, Message: provider.NewTextMessage(provider.RoleAssistant, "done 2")},
		}
		id, ok := FindCutBoundary(msgs, 1)
		if !ok || id != 1 {
			t.Fatalf("got (%d, %v), want (1, true)", id, ok)
		}
	})

	t.Run("never leaves RoleTool at start of kept tail", func(t *testing.T) {
		// Edge case: keepTurns=0 ending with assistant tool_call (should back up past it).
		msgs := []store.StoredMessage{
			{ID: 1, Message: provider.NewTextMessage(provider.RoleUser, "turn 1")},
			{ID: 2, Message: toolCallMsg},
		}
		id, ok := FindCutBoundary(msgs, 0)
		if !ok || id != 1 {
			t.Fatalf("got (%d, %v), want (1, true)", id, ok)
		}

		// If the only messages are Assistant(ToolCall) + Tool, cannot split or cut before Tool.
		onlyToolPair := []store.StoredMessage{
			{ID: 10, Message: toolCallMsg},
			{ID: 11, Message: toolResultMsg},
		}
		// keepTurns=0 can compact the complete pair together (through ID=11).
		id, ok = FindCutBoundary(onlyToolPair, 0)
		if !ok || id != 11 {
			t.Fatalf("complete pair keepTurns=0: got (%d, %v), want (11, true)", id, ok)
		}
	})
}

func TestPruneToolOutputsDeterministicAndPreservesInvariants(t *testing.T) {
	sig := []byte{0x01, 0x02, 0xfe, 0xff}
	largeBody := strings.Repeat("x", 3000)
	smallBody := "short output"
	largeErrBody := strings.Repeat("E", 2500)

	raw := []store.StoredMessage{
		{ID: 1, Message: provider.NewTextMessage(provider.RoleUser, "turn 1")},
		{
			ID: 2,
			Message: provider.Message{
				Role: provider.RoleAssistant,
				Parts: []provider.Part{
					{Kind: provider.PartThought, Text: "reasoning 1", ThoughtSignature: sig},
					{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c1", Name: "read_file", Args: map[string]any{"path": "big.txt"}}},
					{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c2", Name: "bash", Args: map[string]any{"command": "fail"}}},
					{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c3", Name: "list_dir"}},
				},
			},
		},
		{
			ID: 3,
			Message: provider.NewToolResultMessage(
				provider.ToolResult{CallID: "c1", Name: "read_file", Content: map[string]any{"content": largeBody}},
				provider.ToolResult{CallID: "c2", Name: "bash", Content: map[string]any{"stderr": largeErrBody}, IsError: true},
				provider.ToolResult{CallID: "c3", Name: "list_dir", Content: map[string]any{"entries": smallBody}},
			),
		},
		{ID: 4, Message: provider.NewTextMessage(provider.RoleAssistant, "summary 1")},
		// Turn 2 (protected tail when keepTurns=1) also has a large tool output that MUST remain verbatim.
		{ID: 5, Message: provider.NewTextMessage(provider.RoleUser, "turn 2")},
		{
			ID: 6,
			Message: provider.Message{
				Role: provider.RoleAssistant,
				Parts: []provider.Part{
					{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c4", Name: "read_file"}},
				},
			},
		},
		{
			ID: 7,
			Message: provider.NewToolResultMessage(
				provider.ToolResult{CallID: "c4", Name: "read_file", Content: map[string]any{"content": largeBody}},
			),
		},
		{ID: 8, Message: provider.NewTextMessage(provider.RoleAssistant, "summary 2")},
	}

	res, err := PruneToolOutputs(raw, PruneOptions{KeepTurns: 1, MaxToolBytes: 2048})
	if err != nil {
		t.Fatalf("PruneToolOutputs: %v", err)
	}
	if res.ThroughMessageID != 4 {
		t.Errorf("ThroughMessageID = %d, want 4", res.ThroughMessageID)
	}
	if res.PrunedCount != 2 {
		t.Errorf("PrunedCount = %d, want 2 (c1 and c2)", res.PrunedCount)
	}
	if res.TokensAfter >= res.TokensBefore {
		t.Errorf("expected TokensAfter (%d) < TokensBefore (%d)", res.TokensAfter, res.TokensBefore)
	}
	if res.MetadataJSON != `{"max_tool_bytes":2048}` {
		t.Errorf("MetadataJSON = %q, want %q", res.MetadataJSON, `{"max_tool_bytes":2048}`)
	}

	// Verify raw input was NOT mutated.
	if got := raw[2].Message.Parts[0].ToolResult.Content["content"]; got != largeBody {
		t.Fatalf("raw input message was mutated!")
	}

	// Verify Thought and ThoughtSignature are intact.
	asst1 := res.Messages[1]
	if asst1.Parts[0].Kind != provider.PartThought || asst1.Parts[0].Text != "reasoning 1" {
		t.Errorf("PartThought altered: %+v", asst1.Parts[0])
	}
	if !bytes.Equal(asst1.Parts[0].ThoughtSignature, sig) {
		t.Errorf("ThoughtSignature altered: got %x, want %x", asst1.Parts[0].ThoughtSignature, sig)
	}

	// Verify pruned tool results (c1 and c2) and unpruned small result (c3).
	tool1 := res.Messages[2]
	tr1 := tool1.Parts[0].ToolResult
	if tr1.CallID != "c1" || tr1.Name != "read_file" || tr1.IsError {
		t.Errorf("tr1 metadata altered: %+v", tr1)
	}
	if tr1.Content["pruned"] != true || tr1.Content["tool"] != "read_file" {
		t.Errorf("tr1 stub unexpected: %+v", tr1.Content)
	}
	if origBytes, ok := tr1.Content["original_bytes"].(int); !ok || origBytes <= 3000 {
		t.Errorf("tr1 original_bytes = %v, want > 3000", tr1.Content["original_bytes"])
	}

	// IsError: true result must be pruned uniformly while preserving IsError: true.
	tr2 := tool1.Parts[1].ToolResult
	if tr2.CallID != "c2" || tr2.Name != "bash" || !tr2.IsError {
		t.Errorf("tr2 metadata altered: %+v", tr2)
	}
	if tr2.Content["pruned"] != true || tr2.Content["tool"] != "bash" {
		t.Errorf("tr2 stub unexpected: %+v", tr2.Content)
	}

	// Small tool result must stay verbatim.
	tr3 := tool1.Parts[2].ToolResult
	if tr3.Content["entries"] != smallBody {
		t.Errorf("tr3 small output altered: %+v", tr3.Content)
	}

	// Protected tail tool result (ID=7) must stay verbatim.
	tailTool := res.Messages[6].Parts[0].ToolResult
	if tailTool.Content["content"] != largeBody {
		t.Errorf("protected tail tool result was pruned unexpectedly")
	}

	// Verify ApplyToolPrune reproduces the exact same projection deterministically.
	meta, err := DecodeToolPruneMetadata(res.MetadataJSON)
	if err != nil {
		t.Fatalf("DecodeToolPruneMetadata: %v", err)
	}
	replayed, count := ApplyToolPrune(raw, res.ThroughMessageID, meta.MaxToolBytes)
	if count != res.PrunedCount {
		t.Errorf("ApplyToolPrune count = %d, want %d", count, res.PrunedCount)
	}
	if !reflect.DeepEqual(replayed, res.Messages) {
		t.Errorf("ApplyToolPrune output differs from PruneToolOutputs")
	}
}

func TestPruneToolOutputsNoOpWhenNothingExceedsThreshold(t *testing.T) {
	raw := []store.StoredMessage{
		{ID: 1, Message: provider.NewTextMessage(provider.RoleUser, "u1")},
		{ID: 2, Message: provider.NewTextMessage(provider.RoleAssistant, "a1")},
		{ID: 3, Message: provider.NewTextMessage(provider.RoleUser, "u2")},
		{ID: 4, Message: provider.NewTextMessage(provider.RoleAssistant, "a2")},
	}
	res, err := PruneToolOutputs(raw, PruneOptions{KeepTurns: 1, MaxToolBytes: 2048})
	if err != nil {
		t.Fatalf("PruneToolOutputs: %v", err)
	}
	if res.PrunedCount != 0 || res.ThroughMessageID != 0 {
		t.Errorf("expected no-op, got PrunedCount=%d ThroughMessageID=%d", res.PrunedCount, res.ThroughMessageID)
	}
	if res.TokensBefore != res.TokensAfter {
		t.Errorf("expected equal tokens on no-op, got %d vs %d", res.TokensBefore, res.TokensAfter)
	}
}

func TestToolPruneMetadataCodec(t *testing.T) {
	meta, err := DecodeToolPruneMetadata("")
	if err != nil || meta.MaxToolBytes != DefaultMaxToolBytes {
		t.Fatalf("empty metadata: got (%+v, %v), want default %d", meta, err, DefaultMaxToolBytes)
	}
	meta, err = DecodeToolPruneMetadata("{}")
	if err != nil || meta.MaxToolBytes != DefaultMaxToolBytes {
		t.Fatalf("{} metadata: got (%+v, %v), want default %d", meta, err, DefaultMaxToolBytes)
	}
	if _, err := DecodeToolPruneMetadata(`{"max_tool_bytes":0}`); err == nil {
		t.Error("expected error for max_tool_bytes=0")
	}
	if _, err := DecodeToolPruneMetadata(`not-json`); err == nil {
		t.Error("expected error for invalid JSON")
	}
	if _, err := EncodeToolPruneMetadata(0); err == nil {
		t.Error("expected error for EncodeToolPruneMetadata(0)")
	}
}

func TestBoundaryEdgeCases(t *testing.T) {
	toolCallMsg := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c1", Name: "bash"}},
		},
	}
	toolResultMsg := provider.NewToolResultMessage(provider.ToolResult{
		CallID:  "c1",
		Name:    "bash",
		Content: map[string]any{"out": "ok"},
	})

	t.Run("FindCutIndex empty and negative keepTurns", func(t *testing.T) {
		if idx, ok := FindCutIndex(nil, 2); ok || idx != -1 {
			t.Fatalf("empty FindCutIndex = (%d, %v), want (-1, false)", idx, ok)
		}

		// 5 turns with negative keepTurns uses DefaultKeepTurns (4) -> cuts after turn 1 (idx 1).
		var msgs []provider.Message
		for i := 0; i < 5; i++ {
			msgs = append(msgs,
				provider.NewTextMessage(provider.RoleUser, "u"),
				provider.NewTextMessage(provider.RoleAssistant, "a"),
			)
		}
		if idx, ok := FindCutIndex(msgs, -1); !ok || idx != 1 {
			t.Fatalf("FindCutIndex(-1) = (%d, %v), want (1, true)", idx, ok)
		}
	})

	t.Run("FindIntraTurnCutBoundary and FindIntraTurnCutIndex edge cases", func(t *testing.T) {
		if id, ok := FindIntraTurnCutBoundary(nil, 2); ok || id != 0 {
			t.Fatalf("empty FindIntraTurnCutBoundary = (%d, %v), want (0, false)", id, ok)
		}
		if idx, ok := FindIntraTurnCutIndex(nil, 2); ok || idx != -1 {
			t.Fatalf("empty FindIntraTurnCutIndex = (%d, %v), want (-1, false)", idx, ok)
		}

		// Too few assistant steps for keepRecentSteps=2 -> returns false.
		short := []store.StoredMessage{
			{ID: 1, Message: provider.NewTextMessage(provider.RoleUser, "u")},
			{ID: 2, Message: provider.NewTextMessage(provider.RoleAssistant, "a1")},
		}
		if id, ok := FindIntraTurnCutBoundary(short, 2); ok || id != 0 {
			t.Fatalf("short FindIntraTurnCutBoundary(2) = (%d, %v), want (0, false)", id, ok)
		}

		// Negative keepRecentSteps defaults to DefaultKeepRecentSteps (2).
		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "u"),
			provider.NewTextMessage(provider.RoleAssistant, "a1"),
			provider.NewTextMessage(provider.RoleAssistant, "a2"),
			provider.NewTextMessage(provider.RoleAssistant, "a3"),
		}
		if idx, ok := FindIntraTurnCutIndex(msgs, -5); !ok || idx != 1 {
			t.Fatalf("FindIntraTurnCutIndex(-5) = (%d, %v), want (1, true)", idx, ok)
		}

		// keepRecentSteps=0 cuts at last message, walking back if it ends on a ToolCall.
		msgsWithTrailingCall := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "u"),
			toolCallMsg,
		}
		if idx, ok := FindIntraTurnCutIndex(msgsWithTrailingCall, 0); !ok || idx != 0 {
			t.Fatalf("FindIntraTurnCutIndex(0) with trailing tool_call = (%d, %v), want (0, true)", idx, ok)
		}
	})

	t.Run("walkBackToSafeCut avoids RoleTool at tail start and handles uncompactable prefix", func(t *testing.T) {
		// Initial cutIdx=1 has tailStart=2 (RoleTool), so walkBackToSafeCut walks back past idx=1 (ToolCall) to idx=0.
		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "u"),
			toolCallMsg,
			toolResultMsg,
		}
		if idx, ok := walkBackToSafeCut(msgs, 1); !ok || idx != 0 {
			t.Fatalf("walkBackToSafeCut(cutIdx=1) = (%d, %v), want (0, true)", idx, ok)
		}

		// When only [ToolCall, ToolResult] exist and cutIdx=0, walking back reaches -1 -> false.
		onlyPair := []provider.Message{toolCallMsg, toolResultMsg}
		if idx, ok := walkBackToSafeCut(onlyPair, 0); ok || idx != -1 {
			t.Fatalf("walkBackToSafeCut on uncompactable pair = (%d, %v), want (-1, false)", idx, ok)
		}
	})
}

func TestPruneAndEstimateEdgeCases(t *testing.T) {
	t.Run("PruneToolOutputs defaults and short conversation no-op", func(t *testing.T) {
		short := []store.StoredMessage{
			{ID: 1, Message: provider.NewTextMessage(provider.RoleUser, "u1")},
			{ID: 2, Message: provider.NewTextMessage(provider.RoleAssistant, "a1")},
		}
		res, err := PruneToolOutputs(short, PruneOptions{KeepTurns: -1, MaxToolBytes: 0})
		if err != nil {
			t.Fatalf("PruneToolOutputs: %v", err)
		}
		if res.ThroughMessageID != 0 || res.PrunedCount != 0 {
			t.Errorf("expected no-op on short session, got %+v", res)
		}
		if res.MaxToolBytes != DefaultMaxToolBytes {
			t.Errorf("MaxToolBytes = %d, want %d", res.MaxToolBytes, DefaultMaxToolBytes)
		}
		if len(res.Messages) != len(short) {
			t.Errorf("len(Messages) = %d, want %d", len(res.Messages), len(short))
		}
	})

	t.Run("ApplyToolPrune and PruneMessage handle default maxToolBytes and missing ID", func(t *testing.T) {
		large := strings.Repeat("A", DefaultMaxToolBytes+100)
		msg := provider.NewToolResultMessage(provider.ToolResult{
			CallID:  "c1",
			Name:    "read_file",
			Content: map[string]any{"content": large},
		})
		pruned, count := PruneMessage(msg, 0)
		if count != 1 || pruned.Parts[0].ToolResult.Content["pruned"] != true {
			t.Fatalf("PruneMessage(maxToolBytes=0) = (count=%d, content=%+v), want pruned", count, pruned.Parts[0].ToolResult.Content)
		}

		stored := []store.StoredMessage{{ID: 10, Message: msg}}
		out, n := ApplyToolPrune(stored, 999, 0)
		if n != 0 || len(out) != 1 || out[0].Parts[0].ToolResult.Content["content"] != large {
			t.Fatalf("ApplyToolPrune with missing ID should clone verbatim, got n=%d", n)
		}
	})

	t.Run("cloneMap and EstimateMessageTokens handle unmarshalable values", func(t *testing.T) {
		if got := cloneMap(nil); got != nil {
			t.Errorf("cloneMap(nil) = %v, want nil", got)
		}
		ch := make(chan int)
		src := map[string]any{"bad": ch, "ok": "v"}
		cp := cloneMap(src)
		if cp["ok"] != "v" || cp["bad"] != ch {
			t.Errorf("cloneMap fallback copy failed: %+v", cp)
		}

		unmarshalable := provider.Message{
			Role: provider.RoleAssistant,
			Parts: []provider.Part{
				{
					Kind: provider.PartToolCall,
					ToolCall: &provider.ToolCall{
						ID:   "c1",
						Name: "weird",
						Args: map[string]any{"ch": ch},
					},
				},
			},
		}
		if tokens := EstimateMessageTokens(unmarshalable); tokens != 1 {
			t.Errorf("EstimateMessageTokens(unmarshalable) = %d, want 1", tokens)
		}
	})
}
