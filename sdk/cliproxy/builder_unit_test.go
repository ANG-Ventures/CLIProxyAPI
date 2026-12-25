package cliproxy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Configs that do not come from a local file (Home, the git/postgres/object
// stores, embedders) are refused at startup here.
func TestBuilderRefusesUnsafeUnitConfig(t *testing.T) {
	cfg, err := config.ParseConfigBytes([]byte("role: unit\nmax-retry-credentials: 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	service, errBuild := NewBuilder().WithConfig(cfg).WithConfigPath(t.TempDir() + "/config.yaml").Build()
	if service != nil || errBuild == nil || !strings.Contains(errBuild.Error(), "max-retry-credentials") {
		t.Fatalf("Build() = (%v, %v), want a refusal naming max-retry-credentials", service != nil, errBuild)
	}
}

// twoLoginUnitConfig is a safe unit config as Home or a store hands it over,
// with auth-dir then set to a directory holding two credential files.
func twoLoginUnitConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.ParseConfigBytes([]byte(`auth-dir: "` + filepath.ToSlash(t.TempDir()) + `"
max-retry-credentials: 1
routing:
  prompt-cache-policy: "off"
dpx-content-alias:
  enabled: true
  store-directory: "/tmp/map"
  principal: "p"
  session-id: "s"
`))
	if err != nil {
		t.Fatal(err)
	}
	if err = cfg.CheckUnit(); err != nil {
		t.Fatalf("fixture is not a safe unit: %v", err)
	}
	cfg.AuthDir = t.TempDir()
	for _, name := range []string{"a.json", "b.json"} {
		if err = os.WriteFile(filepath.Join(cfg.AuthDir, name), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return cfg
}

func TestBuilderRefusesUnsafeUnitConfigWithTwoLogins(t *testing.T) {
	service, err := NewBuilder().WithConfig(twoLoginUnitConfig(t)).WithConfigPath(t.TempDir() + "/config.yaml").Build()
	if service != nil || err == nil || !strings.Contains(err.Error(), "2 credential files") {
		t.Fatalf("Build() = (%v, %v), want a refusal naming 2 credential files", service != nil, err)
	}
}

// A Home update or a mirrored reload is applied with the refusal recorded, so
// the running unit stops serving.
func TestConfigUpdateRecordsUnsafeUnitConfigWithTwoLogins(t *testing.T) {
	commit := (&Service{cfg: &config.Config{}}).commitConfigUpdate(twoLoginUnitConfig(t))
	if commit.cfg == nil || !strings.Contains(commit.cfg.UnitVerdict, "2 credential files") {
		t.Fatalf("committed config = %+v, want a verdict naming 2 credential files", commit.cfg)
	}
}
