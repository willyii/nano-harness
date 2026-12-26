package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// DefaultGeminiModel is the default Gemini model used when GEMINI_MODEL is unset or empty.
	DefaultGeminiModel = "gemini-3.5-flash-lite"

	envGeminiAPIKey  = "GEMINI_API_KEY"
	envGeminiModel   = "GEMINI_MODEL"
	envNanoHarnessDB = "NANO_HARNESS_DB"

	redactedValue = "[REDACTED]"
)

var userHomeDir = os.UserHomeDir

// Config holds runtime configuration loaded from the environment.
type Config struct {
	GeminiAPIKey string
	DefaultModel string
	WorkDir      string
	DBPath       string
}

// String returns a safe string representation of Config with secrets redacted.
func (c Config) String() string {
	return fmt.Sprintf(
		"Config{GeminiAPIKey:%q, DefaultModel:%q, WorkDir:%q, DBPath:%q}",
		c.redactedAPIKey(),
		c.DefaultModel,
		c.WorkDir,
		c.DBPath,
	)
}

// GoString returns a safe Go-syntax representation of Config with secrets redacted.
func (c Config) GoString() string {
	return fmt.Sprintf(
		"config.Config{GeminiAPIKey:%q, DefaultModel:%q, WorkDir:%q, DBPath:%q}",
		c.redactedAPIKey(),
		c.DefaultModel,
		c.WorkDir,
		c.DBPath,
	)
}

func (c Config) redactedAPIKey() string {
	if c.GeminiAPIKey == "" {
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

	return Config{
		GeminiAPIKey: apiKey,
		DefaultModel: model,
		WorkDir:      workDir,
		DBPath:       dbPath,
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
