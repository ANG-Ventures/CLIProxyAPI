package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const safeUnitYAML = `port: 18799
auth-dir: "AUTH"
request-retry: 0
max-retry-credentials: 1
routing:
  prompt-cache-policy: "off"
dpx-content-alias:
  enabled: true
  store-directory: "/tmp/map"
  principal: "p"
  session-id: "s"
  version: v1
`

func writeUnitConfig(t *testing.T, body string, authFiles int) string {
	t.Helper()
	dir := t.TempDir()
	authDir := filepath.Join(dir, "auth")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range authFiles {
		if err := os.WriteFile(filepath.Join(authDir, string(rune('a'+i))+".json"), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "cpa.yaml")
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(body, "AUTH", filepath.ToSlash(authDir))), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Without a role the old rule decides: any use of dpx-content-alias is a unit.
func TestIsUnit(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  *Config
		want bool
	}{
		"nil":                     {nil, false},
		"empty":                   {&Config{}, false},
		"raw-tool-names only":     {&Config{DPXContentAlias: DPXContentAlias{RawToolNames: []string{"dtlx"}}}, false},
		"alias on":                {&Config{DPXContentAlias: DPXContentAlias{Enabled: true}}, true},
		"lane":                    {&Config{DPXContentAlias: DPXContentAlias{Lane: "dslx"}}, true},
		"lanes":                   {&Config{DPXContentAlias: DPXContentAlias{Lanes: []string{"dslx"}}}, true},
		"wirelog spool":           {&Config{DPXContentAlias: DPXContentAlias{WirelogSpool: "/x"}}, true},
		"stated unit, no section": {&Config{Role: RoleUnit}, true},
		"stated shared":           {&Config{Role: RoleShared}, false},
	} {
		if got := tc.cfg.IsUnit(); got != tc.want {
			t.Errorf("%s: IsUnit() = %v, want %v", name, got, tc.want)
		}
	}
}

// Startup refuses an unsafe unit and names the setting; a reload hands the same
// config back with the refusal recorded, so the running unit stops serving.
func TestUnsafeUnitConfigRefusedAtLoad(t *testing.T) {
	replace := func(old, new string) string {
		if !strings.Contains(safeUnitYAML, old) {
			t.Fatalf("fixture has no %q", old)
		}
		return strings.Replace(safeUnitYAML, old, new, 1)
	}
	for name, tc := range map[string]struct {
		body      string
		authFiles int
		reason    string
	}{
		"request-log":       {safeUnitYAML + "request-log: true\n", 1, "request-log"},
		"debug":             {safeUnitYAML + "debug: true\n", 1, "debug"},
		"request-retry":     {replace("request-retry: 0", "request-retry: 1"), 1, "request-retry"},
		"retry credentials": {replace("max-retry-credentials: 1", "max-retry-credentials: 2"), 1, "max-retry-credentials"},
		"principal":         {replace(`principal: "p"`, `principal: ""`), 1, "principal"},
		"session":           {replace(`session-id: "s"`, `session-id: ""`), 1, "session-id"},
		"store":             {replace(`store-directory: "/tmp/map"`, `store-directory: ""`), 1, "store-directory"},
		"two logins":        {safeUnitYAML, 2, "2 credential files"},
		"policy absent":     {replace(`  prompt-cache-policy: "off"`, `  strategy: "round-robin"`), 1, "prompt-cache-policy"},
		"policy case":       {replace(`"off"`, `"Off"`), 1, "prompt-cache-policy"},
		"stated unit only":  {"role: unit\nmax-retry-credentials: 1\ndebug: true\n", 0, "debug"},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeUnitConfig(t, tc.body, tc.authFiles)
			if cfg, err := LoadConfig(path); err == nil || cfg != nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("LoadConfig = (%v, %v), want a refusal naming %q", cfg != nil, err, tc.reason)
			}
			cfg, err := LoadConfigForReload(path)
			if err != nil {
				t.Fatalf("LoadConfigForReload: %v", err)
			}
			if !strings.Contains(cfg.UnitVerdict, tc.reason) {
				t.Fatalf("reload verdict = %q, want %q", cfg.UnitVerdict, tc.reason)
			}
		})
	}
}

func TestSafeAndSharedConfigsLoad(t *testing.T) {
	for name, body := range map[string]string{
		"unit without role": safeUnitYAML,
		"unit with role":    "role: unit\n" + safeUnitYAML,
		"shared":            "auth-dir: \"AUTH\"\ndebug: true\nrequest-log: true\nrequest-retry: 3\n",
		"shared with role":  "role: shared\nauth-dir: \"AUTH\"\ndebug: true\nrequest-retry: 3\n",
	} {
		authFiles := 1
		if strings.HasPrefix(name, "shared") {
			authFiles = 3
		}
		cfg, err := LoadConfig(writeUnitConfig(t, body, authFiles))
		if err != nil || cfg.UnitVerdict != UnitVerdictSafe {
			t.Fatalf("%s: err=%v cfg=%+v", name, err, cfg)
		}
	}
}

// A bad role is a parse error on every path, a reload included.
func TestInvalidRoleRefused(t *testing.T) {
	for _, body := range []string{"role: Unit\n", "role: units\n", "role: shared\n" + safeUnitYAML} {
		path := writeUnitConfig(t, body, 1)
		if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "role") {
			t.Fatalf("LoadConfig(%q) err = %v", body, err)
		}
		if _, err := LoadConfigForReload(path); err == nil || !strings.Contains(err.Error(), "role") {
			t.Fatalf("LoadConfigForReload(%q) err = %v", body, err)
		}
	}
}

// Moved from PromptCachePolicyAliasSafe: only the literal "off" is accepted.
func TestUnitPromptCachePolicyLiteralOff(t *testing.T) {
	for _, raw := range []string{"", " ", "of", "Off", "OFF", "off ", " off", "shadow", "shadow ", "Shadow", "enforce", "bogus", "off"} {
		cfg := &Config{MaxRetryCredentials: 1, Routing: RoutingConfig{PromptCachePolicy: raw}, DPXContentAlias: DPXContentAlias{Enabled: true, Principal: "p", SessionID: "s", StoreDirectory: "d"}}
		if safe := cfg.CheckUnit() == nil; safe != (raw == "off") {
			t.Errorf("policy %q: safe = %v", raw, safe)
		}
	}
}

// A management save of a v8 file must not archive role as an unknown section.
func TestV8SaveKeepsRole(t *testing.T) {
	path := writeUnitConfig(t, "config-version: 8\nrole: unit\nrouting: {retry: {request-retry: 0, max-retry-credentials: 1}}\n", 0)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Port = 8318
	if err = SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := LoadConfig(path)
	if err != nil || saved.Role != RoleUnit || saved.Port != 8318 {
		t.Fatalf("after save: err=%v, file:\n%s", err, data)
	}
	if err = ValidateV8Config(data); err != nil {
		t.Fatalf("saved file is not valid v8: %v", err)
	}
}

// Every top-level key only this fork has must stay live through a v8 save.
func TestV8SaveKeepsFleetSections(t *testing.T) {
	path := writeUnitConfig(t, `config-version: 8
role: unit
oauth: {auth-dir: "AUTH"}
routing: {prompt-cache-policy: "off", retry: {request-retry: 0, max-retry-credentials: 1}}
dpx-content-alias:
  enabled: true
  store-directory: "/tmp/map"
  principal: "p"
  session-id: "s"
  version: v1
  lanes: [dtlx, dslx]
dpx-claude-extra-models:
  - id: claude-extra
    context-length: 1000
kimi: {platform: plat, device-name: dev}
`, 1)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Port = 8318
	if err = SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("after save: err=%v, file:\n%s", err, data)
	}
	if saved.Port != 8318 {
		t.Errorf("port = %d, want 8318", saved.Port)
	}
	if !cfg.DPXContentAlias.Enabled || !reflect.DeepEqual(saved.DPXContentAlias, cfg.DPXContentAlias) {
		t.Errorf("dpx-content-alias = %+v, want %+v", saved.DPXContentAlias, cfg.DPXContentAlias)
	}
	if len(cfg.DPXClaudeExtraModels) != 1 || !reflect.DeepEqual(saved.DPXClaudeExtraModels, cfg.DPXClaudeExtraModels) {
		t.Errorf("dpx-claude-extra-models = %+v, want %+v", saved.DPXClaudeExtraModels, cfg.DPXClaudeExtraModels)
	}
	if cfg.Kimi.Platform != "plat" || saved.Kimi != cfg.Kimi {
		t.Errorf("kimi = %+v, want %+v", saved.Kimi, cfg.Kimi)
	}
	if err = ValidateV8Config(data); err != nil {
		t.Errorf("saved file is not valid v8: %v", err)
	}
	if t.Failed() {
		t.Logf("saved file:\n%s", data)
	}
}
