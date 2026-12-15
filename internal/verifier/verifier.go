package verifier

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Verdict represents the structured JSON output returned by the semantic verifier.
type Verdict struct {
	Verdict string   `json:"verdict"`
	Reason  string   `json:"reason,omitempty"`
	Issues  []string `json:"issues,omitempty"`
}

// ParseVerdict extracts a Verdict from raw verifier text (supporting fenced JSON blocks).
func ParseVerdict(raw string) (Verdict, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return Verdict{}, fmt.Errorf("empty verifier response")
	}
	start := strings.IndexByte(trimmed, '{')
	end := strings.LastIndexByte(trimmed, '}')
	if start < 0 || end <= start {
		return Verdict{}, fmt.Errorf("no JSON object found in verifier response")
	}
	var v Verdict
	if err := json.Unmarshal([]byte(trimmed[start:end+1]), &v); err != nil {
		return Verdict{}, fmt.Errorf("parse verifier JSON: %w", err)
	}
	v.Verdict = strings.ToUpper(strings.TrimSpace(v.Verdict))
	return v, nil
}
