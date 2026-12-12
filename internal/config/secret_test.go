package config

import (
	"os"
	"path/filepath"
	"testing"
)

func loadYAML(t *testing.T, yaml string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "phei.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

const oneUser = "users:\n  - id: alice\n    routes: [{driver: inbox}]\n"

func TestSecretFromTheEnvironment(t *testing.T) {
	t.Setenv("PHEI_TEST_SECRET", "s3cret")
	c, err := loadYAML(t, "secret_env: PHEI_TEST_SECRET\n"+oneUser)
	if err != nil || c.Secret != "s3cret" {
		t.Fatalf("secret %q, err %v", c.Secret, err)
	}
	if _, err := loadYAML(t, "secret: x\nsecret_env: PHEI_TEST_SECRET\n"+oneUser); err == nil {
		t.Fatal("secret and secret_env together loaded")
	}
	// An unset variable is a mistake, not a random secret per start.
	if _, err := loadYAML(t, "secret_env: PHEI_TEST_SECRET_UNSET\n"+oneUser); err == nil {
		t.Fatal("an unset secret_env loaded")
	}
}

func TestRequireVerifiedEmailNeedsTheEmailClaim(t *testing.T) {
	oidc := "oidc:\n  issuer: https://idp.example.com\n  client_id: phei\n  require_verified_email: true\n"
	if _, err := loadYAML(t, oidc+oneUser); err != nil {
		t.Fatal(err)
	}
	if _, err := loadYAML(t, oidc+"  claim: preferred_username\n"+oneUser); err == nil {
		t.Fatal("require_verified_email with another claim loaded")
	}
}
