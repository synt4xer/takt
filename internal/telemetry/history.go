package telemetry

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// HistoryRecord captures a single historical task execution outcome in .agents/history.jsonl.
type HistoryRecord struct {
	Timestamp       string          `json:"timestamp"`
	RunID           string          `json:"run_id,omitempty"`
	TaskID          string          `json:"task_id"`
	Packages        []string        `json:"packages,omitempty"`
	Status          string          `json:"status"`
	Attempts        int             `json:"attempts"`
	DurationSec     float64         `json:"duration_sec"`
	Phases          *PhaseDurations `json:"phases,omitempty"`
	FailureCategory string          `json:"failure_category"` // none, hook, compile, test, timeout, scope, verifier, other
	Runner          string          `json:"runner,omitempty"`
	Model           string          `json:"model,omitempty"`
	Thinking        string          `json:"thinking,omitempty"`
	CacheHitRate    float64         `json:"cache_hit_rate,omitempty"`
}

// TaskRecommendation summarizes adaptive heuristics for a planned task.
type TaskRecommendation struct {
	TaskID             string
	RecommendedTimeout string
	RecommendedModel   string
	RecommendedThink   string
	FailFastScore      float64
	Bottleneck         string
	Reason             string
}

// ClassifyFailure maps a task error string to a normalized failure taxonomy.
func ClassifyFailure(errMsg string) string {
	lower := strings.ToLower(strings.TrimSpace(errMsg))
	if lower == "" {
		return "none"
	}
	switch {
	case strings.Contains(lower, "timed out") || strings.Contains(lower, "deadline exceeded"):
		return "timeout"
	case strings.Contains(lower, "need_file") || strings.Contains(lower, "outside writable_files") || strings.Contains(lower, "scope"):
		return "scope"
	case strings.Contains(lower, "verifier") || strings.Contains(lower, "semantic"):
		return "verifier"
	case strings.Contains(lower, "pre-commit") || strings.Contains(lower, "hook"):
		return "hook"
	case strings.Contains(lower, "undefined:") || strings.Contains(lower, "syntax error") || strings.Contains(lower, "cannot find") || strings.Contains(lower, "build failed") || strings.Contains(lower, "compile"):
		return "compile"
	case strings.Contains(lower, "fail\t") || strings.Contains(lower, "targeted_check") || strings.Contains(lower, "test"):
		return "test"
	default:
		return "other"
	}
}

// ExtractPackages derives distinct package/directory buckets from writable file paths.
func ExtractPackages(writableFiles []string) []string {
	seen := make(map[string]struct{}, len(writableFiles))
	out := make([]string, 0, len(writableFiles))
	for _, wf := range writableFiles {
		clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(wf)))
		if clean == "" || clean == "." {
			continue
		}
		dir := filepath.ToSlash(filepath.Dir(clean))
		if dir == "." {
			dir = clean
		}
		if _, ok := seen[dir]; !ok {
			seen[dir] = struct{}{}
			out = append(out, dir)
		}
	}
	sort.Strings(out)
	return out
}

// AppendHistory appends a HistoryRecord as a single JSON line to historyPath.
func AppendHistory(historyPath string, rec HistoryRecord) error {
	if strings.TrimSpace(historyPath) == "" {
		return nil
	}
	if rec.Timestamp == "" {
		rec.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	if rec.FailureCategory == "" {
		rec.FailureCategory = "none"
	}
	if err := os.MkdirAll(filepath.Dir(historyPath), 0o755); err != nil {
		return fmt.Errorf("mkdir history dir: %w", err)
	}
	f, err := os.OpenFile(historyPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open history %q: %w", historyPath, err)
	}
	defer func() { _ = f.Close() }()
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal history record: %w", err)
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("write history record: %w", err)
	}
	return nil
}

// LoadHistory reads all valid HistoryRecord entries from historyPath.
func LoadHistory(historyPath string) ([]HistoryRecord, error) {
	if strings.TrimSpace(historyPath) == "" {
		return nil, nil
	}
	f, err := os.Open(historyPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open history %q: %w", historyPath, err)
	}
	defer func() { _ = f.Close() }()

	var records []HistoryRecord
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec HistoryRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		records = append(records, rec)
	}
	if err := scanner.Err(); err != nil {
		return records, fmt.Errorf("scan history %q: %w", historyPath, err)
	}
	return records, nil
}

// BuildPackageDurationMap computes the p75 duration in seconds for each package
// present in the supplied history records.
func BuildPackageDurationMap(records []HistoryRecord) map[string]float64 {
	byPkg := make(map[string][]float64)
	for _, rec := range records {
		if rec.DurationSec < 0 {
			continue
		}
		for _, pkg := range rec.Packages {
			pkg = strings.TrimSpace(pkg)
			if pkg == "" {
				continue
			}
			byPkg[pkg] = append(byPkg[pkg], rec.DurationSec)
		}
	}
	out := make(map[string]float64, len(byPkg))
	for pkg, durations := range byPkg {
		out[pkg] = percentile75(durations)
	}
	return out
}

// HistoricalPackageP75 loads historyPath (best-effort) and returns p75 durations per package.
func HistoricalPackageP75(historyPath string) map[string]float64 {
	records, err := LoadHistory(historyPath)
	if err != nil || len(records) == 0 {
		return map[string]float64{}
	}
	return BuildPackageDurationMap(records)
}

func percentile75(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	rank := int(math.Ceil(0.75*float64(len(sorted)))) - 1
	if rank < 0 {
		rank = 0
	}
	if rank >= len(sorted) {
		rank = len(sorted) - 1
	}
	return sorted[rank]
}

// RecommendForTasks produces data-backed timeout, thinking, model, and fail-fast
// recommendations from historical runs matching task IDs or overlapping packages.
func RecommendForTasks(records []HistoryRecord, taskIDs []string, taskPackages map[string][]string) []TaskRecommendation {
	if len(records) == 0 || len(taskIDs) == 0 {
		return nil
	}

	type bucketStats struct {
		total        int
		failures     int
		timeouts     int
		maxDuration  float64
		modelWins    map[string]int
		modelTotals  map[string]int
		thinkWins    map[string]int
		phaseTotals  PhaseDurations
		phaseSamples int
	}

	newStats := func() *bucketStats {
		return &bucketStats{
			modelWins:   make(map[string]int),
			modelTotals: make(map[string]int),
			thinkWins:   make(map[string]int),
		}
	}

	byPkg := make(map[string]*bucketStats)
	byTask := make(map[string]*bucketStats)
	for _, rec := range records {
		update := func(b *bucketStats) {
			b.total++
			if rec.Status != "DONE" {
				b.failures++
			}
			if rec.FailureCategory == "timeout" {
				b.timeouts++
			}
			if rec.DurationSec > b.maxDuration {
				b.maxDuration = rec.DurationSec
			}
			if rec.Model != "" {
				b.modelTotals[rec.Model]++
				if rec.Status == "DONE" {
					b.modelWins[rec.Model]++
				}
			}
			if rec.Thinking != "" && rec.Status == "DONE" {
				b.thinkWins[rec.Thinking]++
			}
			if rec.Phases != nil && rec.Phases.HasData() {
				b.phaseTotals.Add(*rec.Phases)
				b.phaseSamples++
			}
		}
		if rec.TaskID != "" {
			if byTask[rec.TaskID] == nil {
				byTask[rec.TaskID] = newStats()
			}
			update(byTask[rec.TaskID])
		}
		for _, pkg := range rec.Packages {
			if byPkg[pkg] == nil {
				byPkg[pkg] = newStats()
			}
			update(byPkg[pkg])
		}
	}

	var recs []TaskRecommendation
	for _, id := range taskIDs {
		agg := newStats()
		if b, ok := byTask[id]; ok {
			agg.total += b.total
			agg.failures += b.failures
			agg.timeouts += b.timeouts
			agg.maxDuration = math.Max(agg.maxDuration, b.maxDuration)
			for m, c := range b.modelWins {
				agg.modelWins[m] += c
			}
			for m, c := range b.modelTotals {
				agg.modelTotals[m] += c
			}
			for t, c := range b.thinkWins {
				agg.thinkWins[t] += c
			}
		}
		for _, pkg := range taskPackages[id] {
			if b, ok := byPkg[pkg]; ok {
				agg.total += b.total
				agg.failures += b.failures
				agg.timeouts += b.timeouts
				agg.maxDuration = math.Max(agg.maxDuration, b.maxDuration)
				for m, c := range b.modelWins {
					agg.modelWins[m] += c
				}
				for m, c := range b.modelTotals {
					agg.modelTotals[m] += c
				}
				for t, c := range b.thinkWins {
					agg.thinkWins[t] += c
				}
				agg.phaseTotals.Add(b.phaseTotals)
				agg.phaseSamples += b.phaseSamples
			}
		}
		if agg.total == 0 {
			continue
		}

		failRate := float64(agg.failures) / float64(agg.total)
		rec := TaskRecommendation{
			TaskID:        id,
			FailFastScore: failRate,
		}
		var reasons []string
		if agg.timeouts > 0 || agg.maxDuration >= 180 {
			recSec := math.Ceil(math.Max(agg.maxDuration*1.5, 300)/60) * 60
			rec.RecommendedTimeout = fmt.Sprintf("%dm", int(recSec/60))
			reasons = append(reasons, fmt.Sprintf("max_dur=%.0fs timeouts=%d", agg.maxDuration, agg.timeouts))
		}
		if failRate >= 0.4 {
			rec.RecommendedThink = "high"
			reasons = append(reasons, fmt.Sprintf("fail_rate=%.0f%%", failRate*100))
		} else {
			bestThink := ""
			bestThinkCnt := 0
			for th, cnt := range agg.thinkWins {
				if cnt > bestThinkCnt {
					bestThinkCnt = cnt
					bestThink = th
				}
			}
			if bestThink != "" {
				rec.RecommendedThink = bestThink
			}
		}

		bestModel := ""
		bestScore := -1.0
		for m, tot := range agg.modelTotals {
			if tot == 0 {
				continue
			}
			rate := float64(agg.modelWins[m]) / float64(tot)
			if rate > bestScore {
				bestScore = rate
				bestModel = m
			}
		}
		if bestModel != "" && bestScore >= 0.5 {
			rec.RecommendedModel = bestModel
		}
		if agg.phaseSamples > 0 {
			if name, totalVal, share := agg.phaseTotals.Bottleneck(); name != "" {
				avgVal := totalVal / float64(agg.phaseSamples)
				rec.Bottleneck = fmt.Sprintf("%s (%.0f%%, avg %.1fs)", name, share*100, avgVal)
			}
		}
		if len(reasons) == 0 {
			reasons = append(reasons, fmt.Sprintf("samples=%d success_rate=%.0f%%", agg.total, (1-failRate)*100))
		}
		rec.Reason = strings.Join(reasons, ", ")
		recs = append(recs, rec)
	}

	sort.Slice(recs, func(i, j int) bool {
		if recs[i].FailFastScore != recs[j].FailFastScore {
			return recs[i].FailFastScore > recs[j].FailFastScore
		}
		return recs[i].TaskID < recs[j].TaskID
	})
	return recs
}
