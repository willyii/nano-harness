package compact

import (
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
)

// DefaultKeepTurns is the default number of recent user turns kept verbatim
// during compaction.
const DefaultKeepTurns = 4

// FindCutBoundary returns the DB ID of the last message eligible for compaction
// while protecting the last keepTurns user-initiated turns and preserving hard
// protocol invariants:
//
//  1. Never cut between a RoleAssistant message containing PartToolCall and its
//     subsequent RoleTool message.
//  2. Never leave a RoleTool message at the start of the kept tail.
//  3. Never modify or strip PartThought or ThoughtSignature on any message.
//
// Returns (0, false) if the conversation is too short to compact safely.
func FindCutBoundary(messages []store.StoredMessage, keepTurns int) (int64, bool) {
	if len(messages) == 0 {
		return 0, false
	}
	if keepTurns < 0 {
		keepTurns = DefaultKeepTurns
	}

	var cutIdx int
	if keepTurns == 0 {
		cutIdx = len(messages) - 1
	} else {
		userTurns := 0
		tailStart := -1
		for i := len(messages) - 1; i >= 0; i-- {
			if messages[i].Message.Role == provider.RoleUser {
				userTurns++
				if userTurns == keepTurns {
					tailStart = i
					break
				}
			}
		}
		if tailStart <= 0 {
			return 0, false
		}
		cutIdx = tailStart - 1
	}

	// Walk backward until the boundary satisfies all protocol invariants.
	for cutIdx >= 0 {
		tailStart := cutIdx + 1
		// Invariant 2 (and Invariant 1 when RoleAssistant(ToolCall) precedes RoleTool):
		// never start the kept tail with a RoleTool message.
		if tailStart < len(messages) && messages[tailStart].Message.Role == provider.RoleTool {
			cutIdx--
			continue
		}
		// Invariant 1: never end the compacted prefix on an assistant message
		// containing tool calls.
		if messages[cutIdx].Message.Role == provider.RoleAssistant && len(messages[cutIdx].Message.ToolCalls()) > 0 {
			cutIdx--
			continue
		}
		break
	}

	if cutIdx < 0 {
		return 0, false
	}
	return messages[cutIdx].ID, true
}
