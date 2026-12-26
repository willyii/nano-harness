package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func unsetEnv(t *testing.T, key string) {
	t.Helper()
	orig, existed := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s: %v", key, err)
	}
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv(key, orig)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func writeTempEnvFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp env file: %v", err)
	}
	return path
}

func TestLoadFromOSEnv(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "os-secret-key")
	t.Setenv("GEMINI_MODEL", "gemini-3.8-flash")

	wantWorkDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}

	cfg, err := Load(filepath.Join(t.TempDir(), "nonexistent.env"))
	if err != nil {
		t.Fatalf("Load returned unexpected error: %v", err)
	}

	if cfg.GeminiAPIKey != "os-secret-key" {
		t.Errorf("GeminiAPIKey = %q, want %q", cfg.GeminiAPIKey, "os-secret-key")
	}
	if cfg.DefaultModel != "gemini-3.8-flash" {
		t.Errorf("DefaultModel = %q, want %q", cfg.DefaultModel, "gemini-3.8-flash")
	}
	if cfg.WorkDir != wantWorkDir {
		t.Errorf("WorkDir = %q, want %q", cfg.WorkDir, wantWorkDir)
	}
}

func TestLoadDefaultsWithMissingEnvFile(t *testing.T) {
	unsetEnv(t, "GEMINI_API_KEY")
	unsetEnv(t, "GEMINI_MODEL")

	wantWorkDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}

	cfg, err := Load(filepath.Join(t.TempDir(), "does-not-exist.env"))
	if err != nil {
		t.Fatalf("Load returned unexpected error: %v", err)
	}

	if cfg.GeminiAPIKey != "" {
		t.Errorf("GeminiAPIKey = %q, want empty string", cfg.GeminiAPIKey)
	}
	if cfg.DefaultModel != DefaultGeminiModel {
		t.Errorf("DefaultModel = %q, want %q", cfg.DefaultModel, DefaultGeminiModel)
	}
	if cfg.WorkDir != wantWorkDir {
		t.Errorf("WorkDir = %q, want %q", cfg.WorkDir, wantWorkDir)
	}
}

func TestLoadEmptyEnvFilePath(t *testing.T) {
	unsetEnv(t, "GEMINI_API_KEY")
	unsetEnv(t, "GEMINI_MODEL")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load(\"\") returned unexpected error: %v", err)
	}
	if cfg.DefaultModel != DefaultGeminiModel {
		t.Errorf("DefaultModel = %q, want %q", cfg.DefaultModel, DefaultGeminiModel)
	}
}

func TestLoadFromDotEnvFallback(t *testing.T) {
	unsetEnv(t, "GEMINI_API_KEY")
	unsetEnv(t, "GEMINI_MODEL")

	envContent := strings.Join([]string{
		"# Comment at top",
		"   # Indented comment",
		"",
		"  GEMINI_API_KEY = \"file-secret=with=equals\"  ",
		"GEMINI_MODEL = 'gemini-3.8-flash'",
		"UNUSED_KEY=ignored",
		"",
	}, "\r\n")

	envPath := writeTempEnvFile(t, ".env", envContent)

	cfg, err := Load(envPath)
	if err != nil {
		t.Fatalf("Load returned unexpected error: %v", err)
	}

	if cfg.GeminiAPIKey != "file-secret=with=equals" {
		t.Errorf("GeminiAPIKey = %q, want %q", cfg.GeminiAPIKey, "file-secret=with=equals")
	}
	if cfg.DefaultModel != "gemini-3.8-flash" {
		t.Errorf("DefaultModel = %q, want %q", cfg.DefaultModel, "gemini-3.8-flash")
	}
}

func TestLoadDotEnvValueParsing(t *testing.T) {
	tests := []struct {
		name      string
		content   string
		wantKey   string
		wantModel string
	}{
		{
			name:      "unquoted whitespace trimmed",
			content:   "  GEMINI_API_KEY  =  plain-key  \n  GEMINI_MODEL  =  gemini-3.8-flash  \n",
			wantKey:   "plain-key",
			wantModel: "gemini-3.8-flash",
		},
		{
			name:      "quoted inner spaces preserved",
			content:   "GEMINI_API_KEY=\"  spaced key  \"\nGEMINI_MODEL='gemini-3.8-flash'\n",
			wantKey:   "  spaced key  ",
			wantModel: "gemini-3.8-flash",
		},
		{
			name:      "empty quoted values",
			content:   "GEMINI_API_KEY=\"\"\nGEMINI_MODEL=''\n",
			wantKey:   "",
			wantModel: DefaultGeminiModel,
		},
		{
			name:      "unmatched quotes left intact",
			content:   "GEMINI_API_KEY=\"unclosed\nGEMINI_MODEL='mixed\"\n",
			wantKey:   "\"unclosed",
			wantModel: "'mixed\"",
		},
		{
			name:      "later duplicate key wins",
			content:   "GEMINI_API_KEY=first\nGEMINI_API_KEY=second\nGEMINI_MODEL=first-model\nGEMINI_MODEL=second-model\n",
			wantKey:   "second",
			wantModel: "second-model",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			unsetEnv(t, "GEMINI_API_KEY")
			unsetEnv(t, "GEMINI_MODEL")

			envPath := writeTempEnvFile(t, ".env", tc.content)
			cfg, err := Load(envPath)
			if err != nil {
				t.Fatalf("Load returned unexpected error: %v", err)
			}
			if cfg.GeminiAPIKey != tc.wantKey {
				t.Errorf("GeminiAPIKey = %q, want %q", cfg.GeminiAPIKey, tc.wantKey)
			}
			if cfg.DefaultModel != tc.wantModel {
				t.Errorf("DefaultModel = %q, want %q", cfg.DefaultModel, tc.wantModel)
			}
		})
	}
}

func TestLoadOSEnvPrecedenceOverDotEnv(t *testing.T) {
	t.Run("non-empty OS env overrides dotenv", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "os-key")
		t.Setenv("GEMINI_MODEL", "os-model")

		envPath := writeTempEnvFile(t, ".env", "GEMINI_API_KEY=file-key\nGEMINI_MODEL=file-model\n")
		cfg, err := Load(envPath)
		if err != nil {
			t.Fatalf("Load returned unexpected error: %v", err)
		}
		if cfg.GeminiAPIKey != "os-key" {
			t.Errorf("GeminiAPIKey = %q, want %q", cfg.GeminiAPIKey, "os-key")
		}
		if cfg.DefaultModel != "os-model" {
			t.Errorf("DefaultModel = %q, want %q", cfg.DefaultModel, "os-model")
		}
	})

	t.Run("explicitly empty OS env overrides dotenv via LookupEnv", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "")
		t.Setenv("GEMINI_MODEL", "")

		envPath := writeTempEnvFile(t, ".env", "GEMINI_API_KEY=file-key\nGEMINI_MODEL=file-model\n")
		cfg, err := Load(envPath)
		if err != nil {
			t.Fatalf("Load returned unexpected error: %v", err)
		}
		if cfg.GeminiAPIKey != "" {
			t.Errorf("GeminiAPIKey = %q, want empty string", cfg.GeminiAPIKey)
		}
		if cfg.DefaultModel != DefaultGeminiModel {
			t.Errorf("DefaultModel = %q, want %q", cfg.DefaultModel, DefaultGeminiModel)
		}
	})
}

func TestLoadMalformedEnvFile(t *testing.T) {
	tests := []struct {
		name        string
		content     string
		wantLineRef string
	}{
		{
			name:        "missing equals sign",
			content:     "# valid comment\n\nNOT_A_PAIR\nGEMINI_API_KEY=ok\n",
			wantLineRef: ":3:",
		},
		{
			name:        "empty key",
			content:     "GEMINI_API_KEY=ok\n=missing-key\n",
			wantLineRef: ":2:",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			envPath := writeTempEnvFile(t, "bad.env", tc.content)
			_, err := Load(envPath)
			if err == nil {
				t.Fatalf("Load(%q) succeeded, want error", envPath)
			}
			msg := err.Error()
			if !strings.Contains(msg, envPath) {
				t.Errorf("error %q does not include file path %q", msg, envPath)
			}
			if !strings.Contains(msg, tc.wantLineRef) {
				t.Errorf("error %q does not include line reference %q", msg, tc.wantLineRef)
			}
		})
	}
}

func TestLoadEnvFileReadError(t *testing.T) {
	dirPath := t.TempDir()
	_, err := Load(dirPath)
	if err == nil {
		t.Fatalf("Load(%q) on directory succeeded, want error", dirPath)
	}
	if !strings.Contains(err.Error(), dirPath) {
		t.Errorf("error %q does not include path %q", err.Error(), dirPath)
	}
}

func TestConfigRedactsAPIKey(t *testing.T) {
	const secret = "super-secret-gemini-api-key-12345"
	cfg := Config{
		GeminiAPIKey: secret,
		DefaultModel: DefaultGeminiModel,
		WorkDir:      "/tmp/work",
	}

	formatted := []struct {
		name string
		out  string
	}{
		{"String", cfg.String()},
		{"GoString", cfg.GoString()},
		{"%s", fmt.Sprintf("%s", cfg)},
		{"%v", fmt.Sprintf("%v", cfg)},
		{"%+v", fmt.Sprintf("%+v", cfg)},
		{"%#v", fmt.Sprintf("%#v", cfg)},
		{"ptr %v", fmt.Sprintf("%v", &cfg)},
		{"ptr %#v", fmt.Sprintf("%#v", &cfg)},
	}

	for _, item := range formatted {
		t.Run(item.name, func(t *testing.T) {
			if strings.Contains(item.out, secret) {
				t.Errorf("%s leaked secret: %s", item.name, item.out)
			}
			if !strings.Contains(item.out, redactedValue) {
				t.Errorf("%s did not include %q: %s", item.name, redactedValue, item.out)
			}
		})
	}

	emptyCfg := Config{
		GeminiAPIKey: "",
		DefaultModel: DefaultGeminiModel,
		WorkDir:      "/tmp/work",
		DBPath:       "/tmp/sessions.db",
	}
	if strings.Contains(emptyCfg.String(), redactedValue) {
		t.Errorf("empty GeminiAPIKey should not show %q: %s", redactedValue, emptyCfg.String())
	}
	if strings.Contains(emptyCfg.GoString(), redactedValue) {
		t.Errorf("empty GeminiAPIKey GoString should not show %q: %s", redactedValue, emptyCfg.GoString())
	}
	if !strings.Contains(emptyCfg.String(), emptyCfg.DBPath) {
		t.Errorf("String() did not include DBPath %q: %s", emptyCfg.DBPath, emptyCfg.String())
	}
	if !strings.Contains(emptyCfg.GoString(), emptyCfg.DBPath) {
		t.Errorf("GoString() did not include DBPath %q: %s", emptyCfg.DBPath, emptyCfg.GoString())
	}
}

func TestLoadDBPath(t *testing.T) {
	t.Run("default uses user home dir", func(t *testing.T) {
		unsetEnv(t, "NANO_HARNESS_DB")

		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatalf("os.UserHomeDir: %v", err)
		}
		want := filepath.Join(home, ".nano-harness", "sessions.db")

		cfg, err := Load(filepath.Join(t.TempDir(), "missing.env"))
		if err != nil {
			t.Fatalf("Load returned unexpected error: %v", err)
		}
		if cfg.DBPath != want {
			t.Errorf("DBPath = %q, want %q", cfg.DBPath, want)
		}
	})

	t.Run("default falls back when UserHomeDir fails", func(t *testing.T) {
		unsetEnv(t, "NANO_HARNESS_DB")

		orig := userHomeDir
		userHomeDir = func() (string, error) {
			return "", errors.New("no home")
		}
		t.Cleanup(func() { userHomeDir = orig })

		want := filepath.Join(".nano-harness", "sessions.db")
		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load returned unexpected error: %v", err)
		}
		if cfg.DBPath != want {
			t.Errorf("DBPath = %q, want %q", cfg.DBPath, want)
		}
	})

	t.Run("OS env sets DBPath", func(t *testing.T) {
		t.Setenv("NANO_HARNESS_DB", "/tmp/os-sessions.db")

		cfg, err := Load(filepath.Join(t.TempDir(), "missing.env"))
		if err != nil {
			t.Fatalf("Load returned unexpected error: %v", err)
		}
		if cfg.DBPath != "/tmp/os-sessions.db" {
			t.Errorf("DBPath = %q, want %q", cfg.DBPath, "/tmp/os-sessions.db")
		}
	})

	t.Run("dotenv fallback sets DBPath", func(t *testing.T) {
		unsetEnv(t, "NANO_HARNESS_DB")

		envPath := writeTempEnvFile(t, ".env", "NANO_HARNESS_DB=/tmp/dotenv-sessions.db\n")
		cfg, err := Load(envPath)
		if err != nil {
			t.Fatalf("Load returned unexpected error: %v", err)
		}
		if cfg.DBPath != "/tmp/dotenv-sessions.db" {
			t.Errorf("DBPath = %q, want %q", cfg.DBPath, "/tmp/dotenv-sessions.db")
		}
	})

	t.Run("OS env takes precedence over dotenv", func(t *testing.T) {
		t.Setenv("NANO_HARNESS_DB", "/tmp/os-override.db")

		envPath := writeTempEnvFile(t, ".env", "NANO_HARNESS_DB=/tmp/dotenv-sessions.db\n")
		cfg, err := Load(envPath)
		if err != nil {
			t.Fatalf("Load returned unexpected error: %v", err)
		}
		if cfg.DBPath != "/tmp/os-override.db" {
			t.Errorf("DBPath = %q, want %q", cfg.DBPath, "/tmp/os-override.db")
		}
	})

	t.Run("explicitly empty OS env overrides dotenv and falls back to default", func(t *testing.T) {
		t.Setenv("NANO_HARNESS_DB", "")

		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatalf("os.UserHomeDir: %v", err)
		}
		want := filepath.Join(home, ".nano-harness", "sessions.db")

		envPath := writeTempEnvFile(t, ".env", "NANO_HARNESS_DB=/tmp/dotenv-sessions.db\n")
		cfg, err := Load(envPath)
		if err != nil {
			t.Fatalf("Load returned unexpected error: %v", err)
		}
		if cfg.DBPath != want {
			t.Errorf("DBPath = %q, want %q", cfg.DBPath, want)
		}
	})
}

func TestLoadCompactionConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		unsetEnv(t, "NANO_HARNESS_CONTEXT_LIMIT")
		unsetEnv(t, "NANO_HARNESS_COMPACT_THRESHOLD")

		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.ContextLimit != DefaultContextLimit {
			t.Errorf("ContextLimit = %d, want %d", cfg.ContextLimit, DefaultContextLimit)
		}
		if cfg.CompactThreshold != DefaultCompactThreshold {
			t.Errorf("CompactThreshold = %g, want %g", cfg.CompactThreshold, DefaultCompactThreshold)
		}
	})

	t.Run("valid overrides from OS env and dotenv", func(t *testing.T) {
		unsetEnv(t, "NANO_HARNESS_CONTEXT_LIMIT")
		unsetEnv(t, "NANO_HARNESS_COMPACT_THRESHOLD")

		envPath := writeTempEnvFile(t, ".env", "NANO_HARNESS_CONTEXT_LIMIT=64000\nNANO_HARNESS_COMPACT_THRESHOLD=0.8\n")
		cfg, err := Load(envPath)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.ContextLimit != 64000 {
			t.Errorf("ContextLimit = %d, want 64000", cfg.ContextLimit)
		}
		if cfg.CompactThreshold != 0.8 {
			t.Errorf("CompactThreshold = %g, want 0.8", cfg.CompactThreshold)
		}

		t.Setenv("NANO_HARNESS_CONTEXT_LIMIT", "32000")
		t.Setenv("NANO_HARNESS_COMPACT_THRESHOLD", "0.99")
		cfg, err = Load(envPath)
		if err != nil {
			t.Fatalf("Load with OS env: %v", err)
		}
		if cfg.ContextLimit != 32000 {
			t.Errorf("ContextLimit = %d, want 32000", cfg.ContextLimit)
		}
		if cfg.CompactThreshold != 0.99 {
			t.Errorf("CompactThreshold = %g, want 0.99", cfg.CompactThreshold)
		}
	})

	t.Run("invalid context limit", func(t *testing.T) {
		for _, bad := range []string{"0", "-100", "abc"} {
			t.Setenv("NANO_HARNESS_CONTEXT_LIMIT", bad)
			unsetEnv(t, "NANO_HARNESS_COMPACT_THRESHOLD")
			_, err := Load("")
			if !errors.Is(err, ErrInvalidConfig) {
				t.Errorf("limit=%q: err = %v, want ErrInvalidConfig", bad, err)
			}
		}
	})

	t.Run("invalid compact threshold", func(t *testing.T) {
		for _, bad := range []string{"0.1", "0", "-0.5", "1.0", "1.5", "NaN", "Inf", "abc"} {
			unsetEnv(t, "NANO_HARNESS_CONTEXT_LIMIT")
			t.Setenv("NANO_HARNESS_COMPACT_THRESHOLD", bad)
			_, err := Load("")
			if !errors.Is(err, ErrInvalidConfig) {
				t.Errorf("threshold=%q: err = %v, want ErrInvalidConfig", bad, err)
			}
		}
	})
}

func TestLoadServerConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		unsetEnv(t, "NANO_HARNESS_ADDR")
		unsetEnv(t, "NANO_HARNESS_API_TOKEN")
		unsetEnv(t, "NANO_HARNESS_ALLOWED_WORKDIRS")

		cfg, err := Load(filepath.Join(t.TempDir(), "missing.env"))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.ServerAddr != DefaultServerAddr {
			t.Errorf("ServerAddr = %q, want %q", cfg.ServerAddr, DefaultServerAddr)
		}
		if cfg.APIToken != "" {
			t.Errorf("APIToken = %q, want empty", cfg.APIToken)
		}
		if len(cfg.AllowedWorkDirs) != 0 {
			t.Errorf("AllowedWorkDirs = %v, want empty", cfg.AllowedWorkDirs)
		}
	})

	t.Run("dotenv fallback and comma-separated trimming", func(t *testing.T) {
		unsetEnv(t, "NANO_HARNESS_ADDR")
		unsetEnv(t, "NANO_HARNESS_API_TOKEN")
		unsetEnv(t, "NANO_HARNESS_ALLOWED_WORKDIRS")

		envContent := strings.Join([]string{
			"NANO_HARNESS_ADDR=127.0.0.1:9090",
			"NANO_HARNESS_API_TOKEN=dotenv-bearer-token",
			"NANO_HARNESS_ALLOWED_WORKDIRS= /tmp/a , , /tmp/b,   ,/tmp/c ",
		}, "\n")
		envPath := writeTempEnvFile(t, ".env", envContent)

		cfg, err := Load(envPath)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.ServerAddr != "127.0.0.1:9090" {
			t.Errorf("ServerAddr = %q, want %q", cfg.ServerAddr, "127.0.0.1:9090")
		}
		if cfg.APIToken != "dotenv-bearer-token" {
			t.Errorf("APIToken = %q, want %q", cfg.APIToken, "dotenv-bearer-token")
		}
		wantDirs := []string{"/tmp/a", "/tmp/b", "/tmp/c"}
		if !slices.Equal(cfg.AllowedWorkDirs, wantDirs) {
			t.Errorf("AllowedWorkDirs = %v, want %v", cfg.AllowedWorkDirs, wantDirs)
		}
	})

	t.Run("OS env overrides dotenv", func(t *testing.T) {
		t.Setenv("NANO_HARNESS_ADDR", "  0.0.0.0:8181  ")
		t.Setenv("NANO_HARNESS_API_TOKEN", "os-bearer-token")
		t.Setenv("NANO_HARNESS_ALLOWED_WORKDIRS", "/var/work1, /var/work2")

		envContent := strings.Join([]string{
			"NANO_HARNESS_ADDR=127.0.0.1:9090",
			"NANO_HARNESS_API_TOKEN=dotenv-bearer-token",
			"NANO_HARNESS_ALLOWED_WORKDIRS=/tmp/a",
		}, "\n")
		envPath := writeTempEnvFile(t, ".env", envContent)

		cfg, err := Load(envPath)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.ServerAddr != "0.0.0.0:8181" {
			t.Errorf("ServerAddr = %q, want %q", cfg.ServerAddr, "0.0.0.0:8181")
		}
		if cfg.APIToken != "os-bearer-token" {
			t.Errorf("APIToken = %q, want %q", cfg.APIToken, "os-bearer-token")
		}
		wantDirs := []string{"/var/work1", "/var/work2"}
		if !slices.Equal(cfg.AllowedWorkDirs, wantDirs) {
			t.Errorf("AllowedWorkDirs = %v, want %v", cfg.AllowedWorkDirs, wantDirs)
		}
	})

	t.Run("explicitly empty OS env overrides dotenv and resets to defaults", func(t *testing.T) {
		t.Setenv("NANO_HARNESS_ADDR", "")
		t.Setenv("NANO_HARNESS_API_TOKEN", "")
		t.Setenv("NANO_HARNESS_ALLOWED_WORKDIRS", " , , ")

		envContent := strings.Join([]string{
			"NANO_HARNESS_ADDR=127.0.0.1:9090",
			"NANO_HARNESS_API_TOKEN=dotenv-bearer-token",
			"NANO_HARNESS_ALLOWED_WORKDIRS=/tmp/a",
		}, "\n")
		envPath := writeTempEnvFile(t, ".env", envContent)

		cfg, err := Load(envPath)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.ServerAddr != DefaultServerAddr {
			t.Errorf("ServerAddr = %q, want %q", cfg.ServerAddr, DefaultServerAddr)
		}
		if cfg.APIToken != "" {
			t.Errorf("APIToken = %q, want empty", cfg.APIToken)
		}
		if len(cfg.AllowedWorkDirs) != 0 {
			t.Errorf("AllowedWorkDirs = %v, want empty", cfg.AllowedWorkDirs)
		}
	})
}

func TestConfigRedactsAPIToken(t *testing.T) {
	const token = "super-secret-http-bearer-token-98765"
	cfg := Config{
		DefaultModel:    DefaultGeminiModel,
		WorkDir:         "/tmp/work",
		ServerAddr:      DefaultServerAddr,
		APIToken:        token,
		AllowedWorkDirs: []string{"/tmp/work"},
	}

	formatted := []struct {
		name string
		out  string
	}{
		{"String", cfg.String()},
		{"GoString", cfg.GoString()},
		{"%s", fmt.Sprintf("%s", cfg)},
		{"%v", fmt.Sprintf("%v", cfg)},
		{"%+v", fmt.Sprintf("%+v", cfg)},
		{"%#v", fmt.Sprintf("%#v", cfg)},
		{"ptr %v", fmt.Sprintf("%v", &cfg)},
		{"ptr %#v", fmt.Sprintf("%#v", &cfg)},
	}

	for _, item := range formatted {
		t.Run(item.name, func(t *testing.T) {
			if strings.Contains(item.out, token) {
				t.Errorf("%s leaked APIToken: %s", item.name, item.out)
			}
			if !strings.Contains(item.out, redactedValue) {
				t.Errorf("%s did not include %q: %s", item.name, redactedValue, item.out)
			}
		})
	}

	emptyCfg := Config{
		DefaultModel: DefaultGeminiModel,
		WorkDir:      "/tmp/work",
		ServerAddr:   DefaultServerAddr,
		APIToken:     "",
	}
	if strings.Contains(emptyCfg.String(), redactedValue) {
		t.Errorf("empty APIToken should not show %q: %s", redactedValue, emptyCfg.String())
	}
	if strings.Contains(emptyCfg.GoString(), redactedValue) {
		t.Errorf("empty APIToken GoString should not show %q: %s", redactedValue, emptyCfg.GoString())
	}
	if !strings.Contains(emptyCfg.String(), DefaultServerAddr) {
		t.Errorf("String() did not include ServerAddr %q: %s", DefaultServerAddr, emptyCfg.String())
	}
	if !strings.Contains(emptyCfg.GoString(), DefaultServerAddr) {
		t.Errorf("GoString() did not include ServerAddr %q: %s", DefaultServerAddr, emptyCfg.GoString())
	}
}
