package worker

import (
	"sort"
	"strings"
)

var allowedWorkerEnvExact = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
	"TERM": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true, "TZ": true,
	"TMPDIR": true, "TMP": true, "TEMP": true,
	"CARGO_HOME": true, "RUSTUP_HOME": true,
	"NPM_CONFIG_CACHE": true, "PNPM_HOME": true, "NODE_OPTIONS": true,
	"UV_CACHE_DIR": true, "PIP_CACHE_DIR": true, "VIRTUAL_ENV": true,
	"XDG_CACHE_HOME": true, "XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true,
	"http_proxy": true, "https_proxy": true, "no_proxy": true,
	"ANTHROPIC_API_KEY": true, "OPENAI_API_KEY": true, "GEMINI_API_KEY": true,
	"OPENROUTER_API_KEY": true, "GROQ_API_KEY": true,
	"MISTRAL_API_KEY": true, "XAI_API_KEY": true, "DEEPSEEK_API_KEY": true,
	"PI_CODING_AGENT_DIR": true,
	"TOGETHER_API_KEY":    true, "OLLAMA_HOST": true,
	"COLORTERM": true, "NO_COLOR": true, "CI": true,
}

var allowedGoEnvExact = map[string]bool{
	"GOROOT": true, "GOPATH": true, "GOMODCACHE": true, "GOCACHE": true,
	"GOPROXY": true, "GOPRIVATE": true, "GONOPROXY": true, "GONOSUMDB": true,
	"GOSUMDB": true, "GOTOOLCHAIN": true, "GOFLAGS": true, "GOOS": true,
	"GOARCH": true, "GOARM": true, "GOARM64": true, "GOAMD64": true,
	"GO111MODULE": true, "GODEBUG": true, "GOGC": true, "GOMAXPROCS": true,
	"GOMEMLIMIT": true, "GOWORK": true, "GOVERSION": true, "GOBIN": true,
	"GOENV": true, "GOEXE": true, "GOEXPERIMENT": true, "GOINSECURE": true,
	"GOGCCFLAGS": true, "GOHOSTARCH": true, "GOHOSTOS": true, "GOTMPDIR": true,
	"GOMOD": true, "GO386": true, "GOMIPS": true, "GOMIPS64": true,
	"GOPPC64": true, "GORISCV64": true, "GOWASM": true,
}

var deniedWorkerEnvExact = map[string]bool{
	"DATABASE_URL": true, "DIRECT_URL": true, "REDIS_URL": true,
	"GITHUB_TOKEN": true, "GH_TOKEN": true, "GITLAB_TOKEN": true,
	"NPM_TOKEN": true, "PYPI_API_TOKEN": true, "DOCKER_PASSWORD": true,
	"PRIVATE_KEY": true, "SSH_AUTH_SOCK": true,
}

var deniedWorkerEnvPrefixes = []string{
	"AWS_", "AZURE_", "GCP_", "GOOGLE_", "GOGS_", "KUBE", "STRIPE_", "TWILIO_", "SENDGRID_", "SUPABASE_", "VERCEL_", "NETLIFY_",
}

var deniedWorkerEnvSuffixes = []string{
	"_SECRET", "_PASSWORD", "_PASSWD", "_PRIVATE_KEY", "_SESSION_KEY", "_MASTER_KEY", "_ACCESS_KEY", "_SECRET_KEY",
}

// SanitizeWorkerEnv filters host environment variables using an explicit allowlist/denylist
// and injects AGY_RULES_EXCLUDE / AGY_RULES_FORCE_INLINE when provided.
func SanitizeWorkerEnv(env []string, excludeRules, forceInlineRules []string) []string {
	out := make([]string, 0, len(env)+2)
	for _, entry := range env {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		key := entry[:eq]
		upper := strings.ToUpper(key)
		if upper == "AGY_RULES_EXCLUDE" || upper == "AGY_RULES_FORCE_INLINE" {
			continue
		}
		if deniedWorkerEnvExact[upper] {
			continue
		}
		denied := false
		for _, p := range deniedWorkerEnvPrefixes {
			if strings.HasPrefix(upper, p) {
				denied = true
				break
			}
		}
		if denied {
			continue
		}
		for _, s := range deniedWorkerEnvSuffixes {
			if strings.HasSuffix(upper, s) {
				denied = true
				break
			}
		}
		if denied {
			continue
		}
		if allowedWorkerEnvExact[key] || allowedWorkerEnvExact[upper] ||
			allowedGoEnvExact[upper] || strings.HasPrefix(upper, "CGO_") ||
			strings.HasPrefix(upper, "NODE_") || strings.HasPrefix(upper, "NPM_") ||
			strings.HasPrefix(upper, "PNPM_") || strings.HasPrefix(upper, "YARN_") || strings.HasPrefix(upper, "BUN_") ||
			strings.HasPrefix(upper, "CARGO_") || strings.HasPrefix(upper, "RUSTUP_") ||
			strings.HasPrefix(upper, "PIP_") || strings.HasPrefix(upper, "UV_") ||
			strings.HasPrefix(upper, "VIRTUAL_ENV") || strings.HasPrefix(upper, "PYTHONPATH") || strings.HasPrefix(upper, "PYENV_") ||
			strings.HasPrefix(upper, "PI_") || strings.HasPrefix(upper, "AGY_") ||
			strings.HasPrefix(upper, "LC_") || strings.HasPrefix(upper, "XDG_") {
			out = append(out, entry)
		}
	}
	if excludeRules != nil {
		out = append(out, "AGY_RULES_EXCLUDE="+strings.Join(excludeRules, ","))
	}
	if forceInlineRules != nil {
		out = append(out, "AGY_RULES_FORCE_INLINE="+strings.Join(forceInlineRules, ","))
	}
	return MergeWorkerEnv(out, nil)
}

// MergeWorkerEnv deduplicates environment entries by key (preserving order of first
// occurrence while keeping the latest value) and applies overrides on top.
func MergeWorkerEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	indexByKey := make(map[string]int, len(base)+len(overrides))
	for _, entry := range base {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		k := entry[:eq]
		if idx, exists := indexByKey[k]; exists {
			out[idx] = entry
			continue
		}
		indexByKey[k] = len(out)
		out = append(out, entry)
	}
	if len(overrides) > 0 {
		keys := make([]string, 0, len(overrides))
		for k := range overrides {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			entry := k + "=" + overrides[k]
			if idx, exists := indexByKey[k]; exists {
				out[idx] = entry
				continue
			}
			indexByKey[k] = len(out)
			out = append(out, entry)
		}
	}
	return out
}
