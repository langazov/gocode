package session

import "encoding/json"

// estimateTokens approximates token count as chars/4, matching the coarse
// heuristic used for compaction budgeting.
func estimateTokens(text string) int {
	return estimateTokenBytes(len(text))
}

// estimateTokenBytes is estimateTokens for a length already in hand, so a
// caller holding a []byte does not copy it into a string to measure it.
func estimateTokenBytes(n int) int {
	return (n + 3) / 4
}

func estimateJSON(value any) int {
	encoded, err := json.Marshal(value)
	if err != nil {
		return 0
	}
	return estimateTokens(string(encoded))
}
