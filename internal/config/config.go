package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ErrInvalidConfig indicates a configuration value failed validation.
var ErrInvalidConfig = errors.New("config: invalid configuration")

const (
	// DefaultGeminiModel is the default Gemini model used when GEMINI_MODEL is unset or empty.
	DefaultGeminiModel = "gemini-3.5-flash-lite"
	// DefaultContextLimit is the default context token budget for automatic compaction.
	DefaultContextLimit = 128000
	// DefaultCompactThreshold is the default fraction of ContextLimit that triggers auto-compaction.
	DefaultCompactThreshold = 0.75
	// DefaultServerAddr is the default loopback host:port for nano-harness serve.
	DefaultServerAddr = "127.0.0.1:8080"

	envGeminiAPIKey     = "GEMINI_API_KEY"
	envGeminiModel      = "GEMINI_MODEL"
	envNanoHarnessDB    = "NANO_HARNESS_DB"
	envContextLimit     = "NANO_HARNESS_CONTEXT_LIMIT"
	envCompactThreshold = "NANO_HARNESS_COMPACT_THRESHOLD"
	envServerAddr       = "NANO_HARNESS_ADDR"
	envAPIToken         = "NANO_HARNESS_API_TOKEN"
	envAllowedWorkDirs  = "NANO_HARNESS_ALLOWED_WORKDIRS"

	redactedValue = "[REDACTED]"
)

var userHomeDir = os.UserHomeDir

// Config holds runtime configuration loaded from the environment.
type Config struct {
	GeminiAPIKey     string
	DefaultModel     string
	WorkDir          string
	DBPath           string
	ContextLimit     int
	CompactThreshold float64
	ServerAddr       string
	APIToken         string
	AllowedWorkDirs  []string
}

// String returns a safe string representation of Config with secrets redacted.
func (c Config) String() string {
	return fmt.Sprintf(
		"Config{GeminiAPIKey:%q, DefaultModel:%q, WorkDir:%q, DBPath:%q, ContextLimit:%d, CompactThreshold:%g, ServerAddr:%q, APIToken:%q, AllowedWorkDirs:%q}",
		redactSecret(c.GeminiAPIKey),
		c.DefaultModel,
		c.WorkDir,
		c.DBPath,
		c.ContextLimit,
		c.CompactThreshold,
		c.ServerAddr,
		redactSecret(c.APIToken),
		c.AllowedWorkDirs,
	)
}

// GoString returns a safe Go-syntax representation of Config with secrets redacted.
func (c Config) GoString() string {
	return fmt.Sprintf(
		"config.Config{GeminiAPIKey:%q, DefaultModel:%q, WorkDir:%q, DBPath:%q, ContextLimit:%d, CompactThreshold:%g, ServerAddr:%q, APIToken:%q, AllowedWorkDirs:%#v}",
		redactSecret(c.GeminiAPIKey),
		c.DefaultModel,
		c.WorkDir,
		c.DBPath,
		c.ContextLimit,
		c.CompactThreshold,
		c.ServerAddr,
		redactSecret(c.APIToken),
		c.AllowedWorkDirs,
	)
}

func redactSecret(val string) string {
	if val == "" {
		return ""
	}
	return redactedValue
}

// Load reads Config from process environment variables.
// If envFile is non-empty and exists on disk, key=value pairs from envFile are
// used as fallbacks without overwriting already-set process environment variables.
func Load(envFile string) (Config, error) {
	fileValues, err := parseEnvFile(envFile)
	if err != nil {
		return Config{}, err
	}

	workDir, err := os.Getwd()
	if err != nil {
		return Config{}, fmt.Errorf("get working directory: %w", err)
	}

	apiKey, _ := lookupEnv(envGeminiAPIKey, fileValues)
	model, _ := lookupEnv(envGeminiModel, fileValues)
	if strings.TrimSpace(model) == "" {
		model = DefaultGeminiModel
	}
	dbPath, _ := lookupEnv(envNanoHarnessDB, fileValues)
	if strings.TrimSpace(dbPath) == "" {
		dbPath = defaultDBPath()
	}

	contextLimit := DefaultContextLimit
	if rawLimit, ok := lookupEnv(envContextLimit, fileValues); ok && strings.TrimSpace(rawLimit) != "" {
		parsed, err := strconv.Atoi(strings.TrimSpace(rawLimit))
		if err != nil || parsed <= 0 {
			return Config{}, fmt.Errorf("%w: %s must be a positive integer, got %q", ErrInvalidConfig, envContextLimit, rawLimit)
		}
		contextLimit = parsed
	}

	compactThreshold := DefaultCompactThreshold
	if rawThreshold, ok := lookupEnv(envCompactThreshold, fileValues); ok && strings.TrimSpace(rawThreshold) != "" {
		parsed, err := strconv.ParseFloat(strings.TrimSpace(rawThreshold), 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed <= 0.1 || parsed > 0.99 {
			return Config{}, fmt.Errorf("%w: %s must be in (0.1, 0.99], got %q", ErrInvalidConfig, envCompactThreshold, rawThreshold)
		}
		compactThreshold = parsed
	}

	serverAddr, _ := lookupEnv(envServerAddr, fileValues)
	serverAddr = strings.TrimSpace(serverAddr)
	if serverAddr == "" {
		serverAddr = DefaultServerAddr
	}

	apiToken, _ := lookupEnv(envAPIToken, fileValues)

	var allowedWorkDirs []string
	if rawDirs, ok := lookupEnv(envAllowedWorkDirs, fileValues); ok && strings.TrimSpace(rawDirs) != "" {
		for _, seg := range strings.Split(rawDirs, ",") {
			if dir := strings.TrimSpace(seg); dir != "" {
				allowedWorkDirs = append(allowedWorkDirs, dir)
			}
		}
	}

	return Config{
		GeminiAPIKey:     apiKey,
		DefaultModel:     model,
		WorkDir:          workDir,
		DBPath:           dbPath,
		ContextLimit:     contextLimit,
		CompactThreshold: compactThreshold,
		ServerAddr:       serverAddr,
		APIToken:         apiToken,
		AllowedWorkDirs:  allowedWorkDirs,
	}, nil
}

func defaultDBPath() string {
	if home, err := userHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".nano-harness", "sessions.db")
	}
	return filepath.Join(".nano-harness", "sessions.db")
}

func lookupEnv(key string, fallback map[string]string) (string, bool) {
	if val, ok := os.LookupEnv(key); ok {
		return val, true
	}
	val, ok := fallback[key]
	return val, ok
}

func parseEnvFile(path string) (map[string]string, error) {
	values := make(map[string]string)
	if path == "" {
		return values, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return values, nil
		}
		return nil, fmt.Errorf("read env file %q: %w", path, err)
	}

	lines := strings.Split(string(data), "\n")
	for i, rawLine := range lines {
		lineNum := i + 1
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		rawKey, rawVal, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s:%d: malformed env line (expected KEY=VALUE)", path, lineNum)
		}

		key := strings.TrimSpace(rawKey)
		if key == "" {
			return nil, fmt.Errorf("%s:%d: malformed env line (empty key)", path, lineNum)
		}

		values[key] = parseEnvValue(rawVal)
	}

	return values, nil
}

func parseEnvValue(raw string) string {
	val := strings.TrimSpace(raw)
	if len(val) >= 2 {
		if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
			return val[1 : len(val)-1]
		}
	}
	return val
}
