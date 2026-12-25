package watcher

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// A reload that makes a unit's config unsafe must reach the running service with
// the refusal in it. Dropping it as a failed reload would leave the unit serving.
func TestReloadAppliesUnsafeUnitConfigRefusal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	write := func(debug string) {
		t.Helper()
		body := "role: unit\nauth-dir: \"" + filepath.ToSlash(dir) + "\"\nmax-retry-credentials: 1\ndebug: " + debug + "\n"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var verdicts []string
	w := &Watcher{configPath: path, authDir: dir, reloadCallback: func(cfg *config.Config) { verdicts = append(verdicts, cfg.UnitVerdict) }}

	for _, debug := range []string{"false", "true", "false"} {
		write(debug)
		w.ReloadConfigIfChanged()
	}
	if len(verdicts) != 3 || verdicts[0] != config.UnitVerdictSafe || !strings.Contains(verdicts[1], "debug") || verdicts[2] != config.UnitVerdictSafe {
		t.Fatalf("applied verdicts = %q, want safe, a debug refusal, safe", verdicts)
	}
}
