package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

var allConfigEnvKeys = []string{
	"SERVER_PORT",
	"SERVER_ENV",
	"CORS_ALLOWED_ORIGINS",
	"DATABASE_URL",
	"REDIS_HOST",
	"REDIS_PORT",
	"REDIS_PASSWORD",
	"REDIS_DB",
	"RABBITMQ_URL",
	"RABBITMQ_EXCHANGE",
	"JWT_SECRET",
	"JWT_EXPIRATION_HOURS",
	"TYRFINTECH_URL",
	"TYRFINTECH_API_KEY",
	"TYRFINTECH_CALLBACK_URL",
	"TYRFINTECH_WEBHOOK_URL",
}

func unsetConfigEnv(t *testing.T) {
	t.Helper()
	for _, key := range allConfigEnvKeys {
		// t.Setenv registers cleanup to restore the original value (or unset state).
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("failed to unset %s: %v", key, err)
		}
	}
}

func chdirIsolated(t *testing.T) string {
	t.Helper()
	// Nest two levels deep so neither ".env" nor "../../.env" resolves to the repo root .env.
	dir := filepath.Join(t.TempDir(), "a", "b")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Chdir(dir)
	return dir
}

func TestLoad_Defaults(t *testing.T) {
	unsetConfigEnv(t)
	chdirIsolated(t)
	t.Setenv("JWT_SECRET", "test-jwt-secret")

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	want := &Config{
		ServerPort:         "8080",
		ServerEnv:          "development",
		CORSAllowedOrigins: "http://localhost:3000,https://foodeli.talhus.dev",

		DatabaseURL: "postgres://localhost:5432/foodeli_db?sslmode=disable",

		RedisHost: "localhost",
		RedisPort: "6379",
		RedisPass: "",
		RedisDB:   0,

		RabbitMQURL:      "amqp://localhost:5672/",
		RabbitMQExchange: "foodeli.events",

		JWTSecret:          "test-jwt-secret",
		JWTExpirationHours: 72,

		TyrFintechURL:         "http://localhost:8081",
		TyrFintechAPIKey:      "",
		TyrFintechCallbackURL: "http://localhost:3000/orders/callback",
		TyrFintechWebhookURL:  "http://localhost:8080/api/v1/webhooks/tyrfintech",
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load() mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}

func TestLoad_MissingJWTSecretReturnsError(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  bool
		val  string
	}{
		{name: "unset JWT_SECRET", set: false},
		{name: "empty JWT_SECRET", set: true, val: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unsetConfigEnv(t)
			chdirIsolated(t)
			if tc.set {
				t.Setenv("JWT_SECRET", tc.val)
			}

			cfg, err := Load()
			if err == nil {
				t.Fatalf("expected error for missing JWT_SECRET, got cfg=%+v", cfg)
			}
		})
	}
}

func TestLoad_EnvOverrides(t *testing.T) {
	unsetConfigEnv(t)
	chdirIsolated(t)

	envVars := map[string]string{
		"SERVER_PORT":             "9090",
		"SERVER_ENV":              "production",
		"CORS_ALLOWED_ORIGINS":    "https://app.example.com,https://admin.example.com",
		"DATABASE_URL":            "postgres://user:pass@db:5432/prod_db?sslmode=require",
		"REDIS_HOST":              "redis.internal",
		"REDIS_PORT":              "6380",
		"REDIS_PASSWORD":          "s3cr3t",
		"REDIS_DB":                "3",
		"RABBITMQ_URL":            "amqp://admin:admin@mq:5672/vhost",
		"RABBITMQ_EXCHANGE":       "foodeli.prod",
		"JWT_SECRET":              "custom-jwt-secret",
		"JWT_EXPIRATION_HOURS":    "24",
		"TYRFINTECH_URL":          "https://pay.example.com",
		"TYRFINTECH_API_KEY":      "live_key_999",
		"TYRFINTECH_CALLBACK_URL": "https://app.example.com/callback",
		"TYRFINTECH_WEBHOOK_URL":  "https://api.example.com/webhook",
	}
	for k, v := range envVars {
		t.Setenv(k, v)
	}

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	want := &Config{
		ServerPort:         "9090",
		ServerEnv:          "production",
		CORSAllowedOrigins: "https://app.example.com,https://admin.example.com",

		DatabaseURL: "postgres://user:pass@db:5432/prod_db?sslmode=require",

		RedisHost: "redis.internal",
		RedisPort: "6380",
		RedisPass: "s3cr3t",
		RedisDB:   3,

		RabbitMQURL:      "amqp://admin:admin@mq:5672/vhost",
		RabbitMQExchange: "foodeli.prod",

		JWTSecret:          "custom-jwt-secret",
		JWTExpirationHours: 24,

		TyrFintechURL:         "https://pay.example.com",
		TyrFintechAPIKey:      "live_key_999",
		TyrFintechCallbackURL: "https://app.example.com/callback",
		TyrFintechWebhookURL:  "https://api.example.com/webhook",
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load() mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}

func TestLoad_EmptyAndInvalidValuesFallback(t *testing.T) {
	tests := []struct {
		name     string
		env      map[string]string
		checkFn  func(t *testing.T, cfg *Config)
	}{
		{
			name: "invalid REDIS_DB non-numeric falls back to 0",
			env:  map[string]string{"REDIS_DB": "abc"},
			checkFn: func(t *testing.T, cfg *Config) {
				if cfg.RedisDB != 0 {
					t.Errorf("RedisDB = %d, want 0", cfg.RedisDB)
				}
			},
		},
		{
			name: "invalid REDIS_DB float falls back to 0",
			env:  map[string]string{"REDIS_DB": "2.5"},
			checkFn: func(t *testing.T, cfg *Config) {
				if cfg.RedisDB != 0 {
					t.Errorf("RedisDB = %d, want 0", cfg.RedisDB)
				}
			},
		},
		{
			name: "invalid REDIS_DB whitespace-padded falls back to 0",
			env:  map[string]string{"REDIS_DB": " 2 "},
			checkFn: func(t *testing.T, cfg *Config) {
				if cfg.RedisDB != 0 {
					t.Errorf("RedisDB = %d, want 0", cfg.RedisDB)
				}
			},
		},
		{
			name: "empty REDIS_DB falls back to 0",
			env:  map[string]string{"REDIS_DB": ""},
			checkFn: func(t *testing.T, cfg *Config) {
				if cfg.RedisDB != 0 {
					t.Errorf("RedisDB = %d, want 0", cfg.RedisDB)
				}
			},
		},
		{
			name: "invalid JWT_EXPIRATION_HOURS non-numeric falls back to 72",
			env:  map[string]string{"JWT_EXPIRATION_HOURS": "invalid"},
			checkFn: func(t *testing.T, cfg *Config) {
				if cfg.JWTExpirationHours != 72 {
					t.Errorf("JWTExpirationHours = %d, want 72", cfg.JWTExpirationHours)
				}
			},
		},
		{
			name: "invalid JWT_EXPIRATION_HOURS float falls back to 72",
			env:  map[string]string{"JWT_EXPIRATION_HOURS": "12.5"},
			checkFn: func(t *testing.T, cfg *Config) {
				if cfg.JWTExpirationHours != 72 {
					t.Errorf("JWTExpirationHours = %d, want 72", cfg.JWTExpirationHours)
				}
			},
		},
		{
			name: "empty JWT_EXPIRATION_HOURS falls back to 72",
			env:  map[string]string{"JWT_EXPIRATION_HOURS": ""},
			checkFn: func(t *testing.T, cfg *Config) {
				if cfg.JWTExpirationHours != 72 {
					t.Errorf("JWTExpirationHours = %d, want 72", cfg.JWTExpirationHours)
				}
			},
		},
		{
			name: "empty string SERVER_PORT falls back to default",
			env: map[string]string{
				"SERVER_PORT": "",
			},
			checkFn: func(t *testing.T, cfg *Config) {
				if cfg.ServerPort != "8080" {
					t.Errorf("ServerPort = %q, want %q", cfg.ServerPort, "8080")
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			unsetConfigEnv(t)
			chdirIsolated(t)
			t.Setenv("JWT_SECRET", "test-jwt-secret")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() unexpected error: %v", err)
			}
			tc.checkFn(t, cfg)
		})
	}
}

func TestLoad_DotEnvFiles(t *testing.T) {
	tests := []struct {
		name       string
		rootDotEnv string
		localEnv   string
		presetEnv  map[string]string
		wantPort   string
		wantEnv    string
	}{
		{
			name:     "loads from local .env",
			localEnv: "SERVER_PORT=7070\nSERVER_ENV=staging\n",
			wantPort: "7070",
			wantEnv:  "staging",
		},
		{
			name:       "loads from parent ../../.env",
			rootDotEnv: "SERVER_PORT=6060\nSERVER_ENV=testing\n",
			wantPort:   "6060",
			wantEnv:    "testing",
		},
		{
			name:       "existing env var takes precedence over .env files",
			rootDotEnv: "SERVER_PORT=6060\nSERVER_ENV=testing\n",
			localEnv:   "SERVER_PORT=7070\n",
			presetEnv:  map[string]string{"SERVER_PORT": "5050"},
			wantPort:   "5050",
			wantEnv:    "testing",
		},
		{
			name:       "../../.env takes precedence over local .env",
			rootDotEnv: "SERVER_PORT=6060\n",
			localEnv:   "SERVER_PORT=7070\nSERVER_ENV=staging\n",
			wantPort:   "6060",
			wantEnv:    "staging",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			unsetConfigEnv(t)
			dir := chdirIsolated(t)
			t.Setenv("JWT_SECRET", "test-jwt-secret")

			if tc.rootDotEnv != "" {
				rootEnvPath := filepath.Join(dir, "..", "..", ".env")
				if err := os.WriteFile(rootEnvPath, []byte(tc.rootDotEnv), 0o600); err != nil {
					t.Fatalf("failed to write ../../.env: %v", err)
				}
			}
			if tc.localEnv != "" {
				localEnvPath := filepath.Join(dir, ".env")
				if err := os.WriteFile(localEnvPath, []byte(tc.localEnv), 0o600); err != nil {
					t.Fatalf("failed to write .env: %v", err)
				}
			}
			for k, v := range tc.presetEnv {
				t.Setenv(k, v)
			}

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() unexpected error: %v", err)
			}
			if cfg.ServerPort != tc.wantPort {
				t.Errorf("ServerPort = %q, want %q", cfg.ServerPort, tc.wantPort)
			}
			if cfg.ServerEnv != tc.wantEnv {
				t.Errorf("ServerEnv = %q, want %q", cfg.ServerEnv, tc.wantEnv)
			}
		})
	}
}

func TestGetEnv(t *testing.T) {
	tests := []struct {
		name       string
		key        string
		defaultVal string
		set        bool
		value      string
		want       string
	}{
		{
			name:       "unset returns default",
			key:        "TEST_CONFIG_GETENV_UNSET",
			defaultVal: "fallback",
			set:        false,
			want:       "fallback",
		},
		{
			name:       "empty value returns default",
			key:        "TEST_CONFIG_GETENV_EMPTY",
			defaultVal: "fallback",
			set:        true,
			value:      "",
			want:       "fallback",
		},
		{
			name:       "non-empty value overrides default",
			key:        "TEST_CONFIG_GETENV_SET",
			defaultVal: "fallback",
			set:        true,
			value:      "custom",
			want:       "custom",
		},
		{
			name:       "whitespace value is treated as non-empty",
			key:        "TEST_CONFIG_GETENV_SPACE",
			defaultVal: "fallback",
			set:        true,
			value:      " ",
			want:       " ",
		},
		{
			name:       "special characters preserved",
			key:        "TEST_CONFIG_GETENV_SPECIAL",
			defaultVal: "fallback",
			set:        true,
			value:      "postgres://u:p@h:5432/db?sslmode=disable&a=b",
			want:       "postgres://u:p@h:5432/db?sslmode=disable&a=b",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv(tc.key, tc.value)
			} else {
				t.Setenv(tc.key, "")
				if err := os.Unsetenv(tc.key); err != nil {
					t.Fatalf("failed to unset %s: %v", tc.key, err)
				}
			}

			got := getEnv(tc.key, tc.defaultVal)
			if got != tc.want {
				t.Errorf("getEnv(%q, %q) = %q, want %q", tc.key, tc.defaultVal, got, tc.want)
			}
		})
	}
}

func TestGetEnvAsInt(t *testing.T) {
	tests := []struct {
		name       string
		key        string
		defaultVal int
		set        bool
		value      string
		want       int
	}{
		{
			name:       "unset returns default",
			key:        "TEST_CONFIG_INT_UNSET",
			defaultVal: 42,
			set:        false,
			want:       42,
		},
		{
			name:       "empty string returns default",
			key:        "TEST_CONFIG_INT_EMPTY",
			defaultVal: 42,
			set:        true,
			value:      "",
			want:       42,
		},
		{
			name:       "positive integer parsed",
			key:        "TEST_CONFIG_INT_POS",
			defaultVal: 42,
			set:        true,
			value:      "100",
			want:       100,
		},
		{
			name:       "zero integer parsed",
			key:        "TEST_CONFIG_INT_ZERO",
			defaultVal: 42,
			set:        true,
			value:      "0",
			want:       0,
		},
		{
			name:       "negative integer parsed",
			key:        "TEST_CONFIG_INT_NEG",
			defaultVal: 42,
			set:        true,
			value:      "-5",
			want:       -5,
		},
		{
			name:       "non-numeric returns default",
			key:        "TEST_CONFIG_INT_ALPHA",
			defaultVal: 42,
			set:        true,
			value:      "abc",
			want:       42,
		},
		{
			name:       "float string returns default",
			key:        "TEST_CONFIG_INT_FLOAT",
			defaultVal: 42,
			set:        true,
			value:      "3.14",
			want:       42,
		},
		{
			name:       "whitespace padded returns default",
			key:        "TEST_CONFIG_INT_SPACE",
			defaultVal: 42,
			set:        true,
			value:      " 7 ",
			want:       42,
		},
		{
			name:       "overflow integer returns default",
			key:        "TEST_CONFIG_INT_OVERFLOW",
			defaultVal: 42,
			set:        true,
			value:      "999999999999999999999999999999",
			want:       42,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv(tc.key, tc.value)
			} else {
				t.Setenv(tc.key, "")
				if err := os.Unsetenv(tc.key); err != nil {
					t.Fatalf("failed to unset %s: %v", tc.key, err)
				}
			}

			got := getEnvAsInt(tc.key, tc.defaultVal)
			if got != tc.want {
				t.Errorf("getEnvAsInt(%q, %d) = %d, want %d", tc.key, tc.defaultVal, got, tc.want)
			}
		})
	}
}
