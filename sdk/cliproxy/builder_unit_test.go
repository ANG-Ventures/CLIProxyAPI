package cliproxy

import (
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
