package compact

import (
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
)

// DefaultKeepTurns is the default number of recent user turns kept verbatim
// during compaction.
const DefaultKeepTurns = 4

// DefaultKeepRecentSteps is the default number of recent assistant steps kept
// verbatim during intra-turn compaction.
const DefaultKeepRecentSteps = 2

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
	raw := make([]provider.Message, len(messages))
	for i, m := range messages {
		raw[i] = m.Message
	}
	cutIdx, ok := FindCutIndex(raw, keepTurns)
	if !ok {
		return 0, false
	}
	return messages[cutIdx].ID, true
}

// FindCutIndex returns the 0-based index of the last message eligible for
// compaction while protecting the last keepTurns user-initiated turns and
// preserving all protocol invariants.
func FindCutIndex(messages []provider.Message, keepTurns int) (int, bool) {
	if len(messages) == 0 {
		return -1, false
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
			if messages[i].Role == provider.RoleUser {
				userTurns++
				if userTurns == keepTurns {
					tailStart = i
					break
				}
			}
		}
		if tailStart <= 0 {
			return -1, false
		}
		cutIdx = tailStart - 1
	}

	return walkBackToSafeCut(messages, cutIdx)
}

// FindIntraTurnCutBoundary returns the DB ID of the last message eligible for
// intra-turn compaction while protecting the last keepRecentSteps assistant
// steps (each step starting at a RoleAssistant message, including its paired
// RoleTool response) and preserving all protocol invariants.
//
// Returns (0, false) if the conversation does not have enough steps to cut safely.
func FindIntraTurnCutBoundary(messages []store.StoredMessage, keepRecentSteps int) (int64, bool) {
	if len(messages) == 0 {
		return 0, false
	}
	raw := make([]provider.Message, len(messages))
	for i, m := range messages {
		raw[i] = m.Message
	}
	cutIdx, ok := FindIntraTurnCutIndex(raw, keepRecentSteps)
	if !ok {
		return 0, false
	}
	return messages[cutIdx].ID, true
}

// FindIntraTurnCutIndex returns the 0-based index of the last message eligible
// for intra-turn compaction while protecting the last keepRecentSteps assistant
// steps and preserving all protocol invariants.
func FindIntraTurnCutIndex(messages []provider.Message, keepRecentSteps int) (int, bool) {
	if len(messages) == 0 {
		return -1, false
	}
	if keepRecentSteps < 0 {
		keepRecentSteps = DefaultKeepRecentSteps
	}

	var cutIdx int
	if keepRecentSteps == 0 {
		cutIdx = len(messages) - 1
	} else {
		steps := 0
		tailStart := -1
		for i := len(messages) - 1; i >= 0; i-- {
			if messages[i].Role == provider.RoleAssistant {
				steps++
				if steps == keepRecentSteps {
					tailStart = i
					break
				}
			}
		}
		if tailStart <= 0 {
			return -1, false
		}
		cutIdx = tailStart - 1
	}

	return walkBackToSafeCut(messages, cutIdx)
}

func walkBackToSafeCut(messages []provider.Message, cutIdx int) (int, bool) {
	for cutIdx >= 0 {
		tailStart := cutIdx + 1
		// Invariant 2 (and Invariant 1 when RoleAssistant(ToolCall) precedes RoleTool):
		// never start the kept tail with a RoleTool message.
		if tailStart < len(messages) && messages[tailStart].Role == provider.RoleTool {
			cutIdx--
			continue
		}
		// Invariant 1: never end the compacted prefix on an assistant message
		// containing tool calls.
		if messages[cutIdx].Role == provider.RoleAssistant && len(messages[cutIdx].ToolCalls()) > 0 {
			cutIdx--
			continue
		}
		break
	}

	if cutIdx < 0 {
		return -1, false
	}
	return cutIdx, true
}
