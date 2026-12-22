package scheduler

import (
	"errors"
	"strings"

	"github.com/synt4xer/takt/internal/worker"
)

// Sentinel errors mapped to deterministic CLI exit codes for external orchestrators.
var (
	ErrTaskBlocked            = errors.New("task blocked")
	ErrScopeExpansionRequired = errors.New("scope expansion required")
	ErrIntegrateFailed        = errors.New("integration failed")
)

// ExitCodeForError maps scheduler errors to process exit codes:
// 0 = success, 1 = generic error, 2 = BLOCKED, 3 = NEED_FILE scope expansion, 4 = INTEGRATE_FAILED.
func ExitCodeForError(err error) int {
	if err == nil {
		return 0
	}
	switch {
	case errors.Is(err, ErrScopeExpansionRequired):
		return 3
	case errors.Is(err, ErrIntegrateFailed):
		return 4
	case errors.Is(err, ErrTaskBlocked):
		return 2
	default:
		return 1
	}
}

// ExtractScopeRequest extracts the requested file path from a NEED_FILE marker if present.
func ExtractScopeRequest(errText string) string {
	for _, line := range strings.Split(errText, "\n") {
		trimmed := strings.TrimSpace(line)
		if idx := strings.Index(trimmed, "NEED_FILE:"); idx >= 0 {
			req := strings.TrimSpace(trimmed[idx+len("NEED_FILE:"):])
			if req != "" {
				return req
			}
		}
	}
	return worker.ExtractNeedFileRequest([]byte(errText))
}
