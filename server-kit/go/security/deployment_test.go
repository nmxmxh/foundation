package security

import (
	"strings"
	"testing"
)

func TestParseDeploymentEnvAcceptsEverySpelling(t *testing.T) {
	cases := map[string]DeploymentEnv{
		"production": EnvProduction, "Production": EnvProduction, " PROD ": EnvProduction,
		"test": EnvTest, "Testing": EnvTest,
		"development": EnvDevelopment, "DEV": EnvDevelopment,
	}
	for raw, want := range cases {
		if got, err := ParseDeploymentEnv(raw); err != nil || got != want {
			t.Errorf("ParseDeploymentEnv(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
}

func TestParseDeploymentEnvRefusesUnknownValues(t *testing.T) {
	for _, raw := range []string{"", "prodution", "staging", "live", "PROD_1"} {
		if got, err := ParseDeploymentEnv(raw); err == nil || got != "" {
			t.Errorf("ParseDeploymentEnv(%q) = %q, %v; want an error", raw, got, err)
		}
	}
}

func TestPublishedJWTSecretsReturnsACallerOwnedSet(t *testing.T) {
	set := PublishedJWTSecrets("app-value")
	if _, ok := set["app-value"]; !ok {
		t.Error("extra secret is missing")
	}
	delete(set, "dev-change-me")
	again := PublishedJWTSecrets()
	if _, ok := again["dev-change-me"]; !ok {
		t.Error("a caller changed the shared set")
	}
	if _, ok := again["app-value"]; ok {
		t.Error("an extra secret leaked into the shared set")
	}
}

func TestDeploymentPolicyValidate(t *testing.T) {
	const private = "a-private-signing-key"
	origins := []string{"https://example.test"}
	cases := map[string]struct {
		policy DeploymentPolicy
		want   string // empty means accepted
	}{
		"production is complete":       {DeploymentPolicy{Env: "prod", JWTSecret: private, AllowedOrigins: origins}, ""},
		"unknown environment":          {DeploymentPolicy{Env: "staging", JWTSecret: private, AllowedOrigins: origins}, "APP_ENV"},
		"production without a secret":  {DeploymentPolicy{Env: "Production", AllowedOrigins: origins}, "JWT_SECRET is required in production"},
		"auth without a secret":        {DeploymentPolicy{Env: "dev", RequireAuth: true}, "REQUIRE_AUTH"},
		"production without origins":   {DeploymentPolicy{Env: "prod", JWTSecret: private}, "explicit origins"},
		"production wildcard origin":   {DeploymentPolicy{Env: "prod", JWTSecret: private, AllowedOrigins: []string{"https://example.test", "*"}}, "wildcard"},
		"application published secret": {DeploymentPolicy{Env: "prod", JWTSecret: "app-value", AllowedOrigins: origins, PublishedSecrets: []string{"app-value"}}, "published value"},
		"development is open":          {DeploymentPolicy{Env: "dev", JWTSecret: "dev-change-me", AllowedOrigins: []string{"*"}}, ""},
	}
	for secret := range PublishedJWTSecrets() {
		cases["published secret "+secret] = struct {
			policy DeploymentPolicy
			want   string
		}{DeploymentPolicy{Env: "production", JWTSecret: secret, AllowedOrigins: origins}, "published value"}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := tc.policy.Validate()
			if tc.want == "" && err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("Validate() = %v, want text %q", err, tc.want)
			}
		})
	}
}
