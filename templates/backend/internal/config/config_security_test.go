package config

// Security and loader tests for the scaffold-shaped config.go. This file is
// create-mode: projects whose config.go has diverged (another Load signature,
// inline validation, other field names) decline it through
// .foundation-seeds.ignore, which the managed patch
// patch_config_test_shape records automatically.

import (
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/security"
)

func TestRetentionOverrideIsOptional(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("STATE_STORE_DRIVER", "memory")
	t.Setenv("RIVER_RETENTION_TIER", "human")
	for _, value := range []string{"", "6h"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("RIVER_COMPLETED_JOB_RETENTION", value)
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			want := time.Duration(0)
			if value != "" {
				want = 6 * time.Hour
			}
			if cfg.RiverRetentionTier != "human" || cfg.RiverCompletedJobRetention != want {
				t.Fatalf("tier=%q override=%v, want human and %v", cfg.RiverRetentionTier, cfg.RiverCompletedJobRetention, want)
			}
		})
	}
}

// The rules are tested in server-kit/go/security. These tests prove that this
// config applies them: each one fails if Load or validateSecurity drops the call.

func TestProductionRejectsKnownWeakJWTSecrets(t *testing.T) {
	for secret := range security.PublishedJWTSecrets() {
		cfg := &Config{Env: "production", JWTSecret: secret, AllowedOrigins: []string{"https://example.test"}}
		if err := cfg.validateSecurity(); err == nil {
			t.Errorf("production accepted the published JWT_SECRET %q", secret)
		}
	}
}

func TestProductionAcceptsUnknownJWTSecret(t *testing.T) {
	cfg := &Config{Env: "production", JWTSecret: "a-secret-that-is-not-published", AllowedOrigins: []string{"https://example.test"}}
	if err := cfg.validateSecurity(); err != nil {
		t.Fatalf("production rejected a private secret: %v", err)
	}
}

func TestEnvSpellingCannotDowngradePosture(t *testing.T) {
	t.Setenv("STATE_STORE_DRIVER", "memory")
	t.Setenv("JWT_SECRET", "a-secret-that-is-not-published")
	t.Setenv("ALLOWED_ORIGINS", "https://example.test")
	t.Setenv("REQUIRE_AUTH", "")
	t.Setenv("PROTECT_OPERATIONAL_ENDPOINTS", "")
	for _, spelling := range []string{"production", "Production", " PROD "} {
		t.Setenv("APP_ENV", spelling)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() with APP_ENV=%q: %v", spelling, err)
		}
		if !cfg.RequireAuth || !cfg.ProtectOperationalEndpoints || !cfg.IsProduction() {
			t.Errorf("APP_ENV=%q did not give the production posture", spelling)
		}
		if !(&Config{Env: spelling}).IsProduction() {
			t.Errorf("Config{Env: %q}.IsProduction() = false", spelling)
		}
	}
}

func TestUnrecognizedEnvIsRefused(t *testing.T) {
	t.Setenv("STATE_STORE_DRIVER", "memory")
	t.Setenv("APP_ENV", "prodution")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted an unknown APP_ENV")
	}
}
