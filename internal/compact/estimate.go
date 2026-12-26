package compact

import (
	"encoding/json"

	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
)

// EstimateMessageTokens returns a conservative offline token estimate for a
// single message: ceil(jsonBytes / 3), floored at 1.
func EstimateMessageTokens(msg provider.Message) int {
	b, err := json.Marshal(msg)
	if err != nil || len(b) == 0 {
		return 1
	}
	tokens := (len(b) + 2) / 3
	if tokens < 1 {
		return 1
	}
	return tokens
}

// EstimateMessagesTokens sums EstimateMessageTokens across a slice of messages.
func EstimateMessagesTokens(msgs []provider.Message) int {
	total := 0
	for _, m := range msgs {
		total += EstimateMessageTokens(m)
	}
	return total
}

// EstimateStoredMessagesTokens sums EstimateMessageTokens across stored messages.
func EstimateStoredMessagesTokens(msgs []store.StoredMessage) int {
	total := 0
	for _, m := range msgs {
		total += EstimateMessageTokens(m.Message)
	}
	return total
}
