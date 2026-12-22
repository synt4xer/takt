package ui

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// ReadEvents reads NDJSON events from path with seq > afterSeq, optionally filtered by taskID.
// Returns an empty slice without error if path does not exist yet.
func ReadEvents(path string, afterSeq uint64, taskID string, limit int) ([]ProgressEvent, uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, afterSeq, nil
		}
		return nil, afterSeq, fmt.Errorf("open events %q: %w", path, err)
	}
	defer f.Close()

	var out []ProgressEvent
	lastSeq := afterSeq
	taskID = strings.TrimSpace(taskID)

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev ProgressEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.Seq > lastSeq {
			lastSeq = ev.Seq
		}
		if ev.Seq <= afterSeq {
			continue
		}
		if taskID != "" && ev.TaskID != taskID {
			continue
		}
		out = append(out, ev)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return out, lastSeq, fmt.Errorf("scan events %q: %w", path, err)
	}
	return out, lastSeq, nil
}

// FollowEvents polls path for new events with seq > afterSeq until ctx is cancelled
// or onEvent returns an error.
func FollowEvents(ctx context.Context, path string, afterSeq uint64, taskID string, pollInterval time.Duration, onEvent func(ProgressEvent) error) (uint64, error) {
	if pollInterval <= 0 {
		pollInterval = 200 * time.Millisecond
	}
	cursor := afterSeq
	drain := func() error {
		events, next, err := ReadEvents(path, cursor, taskID, 0)
		if err != nil {
			return err
		}
		for _, ev := range events {
			if ev.Seq > cursor {
				cursor = ev.Seq
			}
			if onEvent != nil {
				if cbErr := onEvent(ev); cbErr != nil {
					return cbErr
				}
			}
		}
		if next > cursor {
			cursor = next
		}
		return nil
	}
	if err := drain(); err != nil {
		return cursor, err
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return cursor, nil
		case <-ticker.C:
			if err := drain(); err != nil {
				return cursor, err
			}
		}
	}
}
