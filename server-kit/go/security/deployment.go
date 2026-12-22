package security

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// DeploymentEnv is a canonical deployment environment name.
// Obtain it from ParseDeploymentEnv, so one spelling decides every security default.
type DeploymentEnv string

const (
	// EnvDevelopment is a local environment with open security defaults.
	EnvDevelopment DeploymentEnv = "development"
	// EnvTest is an automated test environment.
	EnvTest DeploymentEnv = "test"
	// EnvProduction is a deployed environment with closed security defaults.
	EnvProduction DeploymentEnv = "production"
)

// ParseDeploymentEnv returns the canonical environment for an APP_ENV value.
// It ignores case and outer space, and accepts the short forms dev, testing, and prod.
//
// It refuses an unknown value. A refused start is visible; a silent change to
// development opens authentication and operational endpoints.
func ParseDeploymentEnv(raw string) (DeploymentEnv, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "development", "dev":
		return EnvDevelopment, nil
	case "test", "testing":
		return EnvTest, nil
	case "production", "prod":
		return EnvProduction, nil
	default:
		return "", fmt.Errorf("APP_ENV %q is not a recognized environment: use development, test, or production", raw)
	}
}

// PublishedJWTSecrets returns the signing keys that are public knowledge, plus the extra values.
// Scaffold placeholders and values that shipped in source or compose files are in the set.
// The caller owns the returned map.
//
// Publication makes a key unsafe, not length: one entry has 64 characters.
func PublishedJWTSecrets(extra ...string) map[string]struct{} {
	published := map[string]struct{}{
		"dev-change-me": {},
		"change-this-to-a-secure-random-string-in-production": {},
		"test-secret-key": {},
		"Nx7Qk2vZpR8mYcJ4hLwT9sBdF3aVuGeHqMoI1jXnKrPyZ0AbCdEfSgUvWiOhLtMn": {},
	}
	for _, secret := range extra {
		published[secret] = struct{}{}
	}
	return published
}

// DeploymentPolicy holds the settings that decide whether a server can start safely.
type DeploymentPolicy struct {
	// Env is the APP_ENV value, in any spelling that ParseDeploymentEnv accepts.
	Env string
	// JWTSecret is the token signing key.
	JWTSecret string
	// RequireAuth reports whether requests must carry a valid token.
	RequireAuth bool
	// AllowedOrigins is the CORS origin list.
	AllowedOrigins []string
	// PublishedSecrets adds signing keys that the application itself has published.
	PublishedSecrets []string
}

// Validate refuses unsafe deployment settings, and names the variable to change.
// Production needs a private signing key and explicit CORS origins.
func (p DeploymentPolicy) Validate() error {
	env, err := ParseDeploymentEnv(p.Env)
	if err != nil {
		return err
	}
	production := env == EnvProduction
	if p.JWTSecret == "" && production {
		return errors.New("JWT_SECRET is required in production")
	}
	if p.JWTSecret == "" && p.RequireAuth {
		return errors.New("JWT_SECRET is required when REQUIRE_AUTH is true")
	}
	if !production {
		return nil
	}
	if _, published := PublishedJWTSecrets(p.PublishedSecrets...)[p.JWTSecret]; published {
		return errors.New("JWT_SECRET is a known placeholder or previously published value; " +
			"generate a fresh secret (openssl rand -base64 48) and rotate any tokens signed with the old one")
	}
	if len(p.AllowedOrigins) == 0 {
		return errors.New("ALLOWED_ORIGINS must contain explicit origins in production")
	}
	if slices.Contains(p.AllowedOrigins, "*") {
		return errors.New("ALLOWED_ORIGINS cannot contain wildcard origins in production")
	}
	return nil
}
