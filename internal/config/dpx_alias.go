package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// DPXContentAlias is default-off and belongs to a dedicated single-session daemon.
// The binding is operator-owned configuration, never caller metadata.
type DPXContentAlias struct {
	Enabled        bool   `yaml:"enabled" json:"enabled"`
	StoreDirectory string `yaml:"store-directory" json:"-"`
	Principal      string `yaml:"principal" json:"-"`
	SessionID      string `yaml:"session-id" json:"-"`
	Version        string `yaml:"version" json:"version"`
	// Lane is the grammar-v2 d lane this daemon serves (e.g. "dtlx"). When set,
	// every request's billing-block entrypoint must be the one that lane's
	// genuine client emits (helps.CheckDPXLaneEntrypoint); DPX never writes it.
	Lane string `yaml:"lane" json:"lane"`
	// Lanes is the set of d lanes one unit serves (e.g. [dtlx, dslx, dlx]).
	// When non-empty it replaces Lane: a request is admitted when its
	// entrypoint fits any lane in the set, and its wirelog row is labelled with
	// the first lane (in this order) that admits it (t_bf75897d).
	Lanes []string `yaml:"lanes" json:"lanes"`
	// RawToolNames lists the lanes (as spelled in Lane/Lanes) whose requests keep
	// tool names and schema property keys as the caller sent them; their prose is
	// still aliased. Empty = names are aliased on every lane (t_d95416af).
	RawToolNames []string `yaml:"raw-tool-names" json:"raw-tool-names"`
	// Wirelog (site W1): when WirelogSpool is set, every upstream request of an
	// alias-enabled daemon appends one digest-only v2 row to this file. The
	// Studio unit keeps it in its RAM state dir and relays rows out.
	WirelogSpool string `yaml:"wirelog-spool" json:"-"`
	WirelogLane  string `yaml:"wirelog-lane" json:"-"`
	WirelogSub   string `yaml:"wirelog-sub" json:"-"`
	// WirelogBodies is the body-capture mode of the wirelog rows (Ace ruling
	// 2026-10-08: full bodies on every lane, on the box, 45 days): "full"
	// (default when empty) adds req.body.raw / res.body.raw beside the digest,
	// "shape" and "none" keep the digest only (the dpx digest is the lane's gate
	// evidence and is never dropped). Full rows go to WirelogBodySpool, a DISK
	// path, never the RAM spool; full with no body spool degrades to the digest
	// row marked bodiesSuspended=no_body_spool.
	WirelogBodies    string `yaml:"wirelog-bodies" json:"-"`
	WirelogBodySpool string `yaml:"wirelog-body-spool" json:"-"`
	// WirelogMinFreeGB is the free-space floor on the body spool's filesystem
	// (0 = the fleet default, 5 GB, same as wirelog.js WIRELOG_MIN_FREE_GB).
	// Below it a full row is written digest-only to the RAM spool, marked
	// bodiesSuspended=low_disk.
	WirelogMinFreeGB float64 `yaml:"wirelog-min-free-gb" json:"-"`
	// AuthFileCount is the number of `*.json` credential files under auth-dir
	// when this config snapshot was (re)loaded (spec one-cliproxyapi-lineage
	// D4 / Phase 2, AC9). One principal = one credential: an alias daemon that
	// sees more than one is the shared-proxy shape and CheckUnit refuses it. It
	// is a LOAD-TIME snapshot taken by the loader (CPA hot-reloads config
	// through the watcher), never a filesystem check on the request path; an
	// auth-dir that grows after start trips the refusal on the next reload, and
	// between reloads the unit's auth-dir tripwire is the detector. Not settable from YAML/JSON: it is
	// exported only because CloneForRuntime cannot copy unexported fields.
	AuthFileCount int `yaml:"-" json:"-"`
}

// DPXAuthDirUnreadable is the AuthFileCount recorded when auth-dir could not be
// listed at load time for a reason other than "does not exist yet". An unknown
// credential shape is treated as the unsafe one (fail closed).
const DPXAuthDirUnreadable = -1

const (
	// RoleShared is a proxy over many logins; RoleUnit is a daemon for one login.
	RoleShared = "shared"
	RoleUnit   = "unit"

	// UnitVerdictSafe is the UnitVerdict of a config that may serve.
	UnitVerdictSafe = "safe"
)

// declared reports whether the dpx-content-alias section is in use: the alias
// is on, or a lane, lane set or wirelog spool is set (a re-sign-only unit).
func (c DPXContentAlias) declared() bool {
	return c.Enabled || len(c.Lanes) > 0 || c.Lane != "" || c.WirelogSpool != ""
}

// IsUnit reports whether this process is a one-login unit: the stated role, or
// without one, whether dpx-content-alias is declared.
func (cfg *Config) IsUnit() bool {
	if cfg == nil {
		return false
	}
	if cfg.Role != "" {
		return cfg.Role == RoleUnit
	}
	return cfg.DPXContentAlias.declared()
}

// validateRole rejects an unknown role, and a stated shared role beside a
// declared dpx-content-alias section, which only a unit may carry.
func (cfg *Config) validateRole() error {
	switch cfg.Role {
	case "", RoleUnit:
		return nil
	case RoleShared:
		if cfg.DPXContentAlias.declared() {
			return errors.New("role: shared cannot be used with dpx-content-alias")
		}
		return nil
	default:
		return fmt.Errorf("role: %q is not shared|unit", cfg.Role)
	}
}

// CheckUnit runs the unsafe-config check of a one-login unit, records the
// result in UnitVerdict and returns the refusal. It runs when a config is
// loaded; the request path only reads UnitVerdict. A shared proxy always passes.
func (cfg *Config) CheckUnit() error {
	err := cfg.validateRole()
	if err == nil && cfg.IsUnit() {
		if reason := cfg.unsafeUnitReason(); reason != "" {
			err = fmt.Errorf("unsafe unit config: %s", reason)
		}
	}
	cfg.UnitVerdict = UnitVerdictSafe
	if err != nil {
		cfg.UnitVerdict = err.Error()
	}
	return err
}

// CheckRunningUnit is CheckUnit for a config about to become the running one: it
// first counts the credential files of the auth-dir in effect, which a store may
// have set after the config was parsed.
func (cfg *Config) CheckRunningUnit() error {
	if cfg.DPXContentAlias.Enabled {
		cfg.DPXContentAlias.SnapshotAuthFiles(cfg.AuthDir)
	}
	return cfg.CheckUnit()
}

// unsafeUnitReason names the first setting a unit must not serve with, or "".
// Spec one-cliproxyapi-lineage §5 D4/D7, §7 Phase 2 Negative (a), AC9.
func (cfg *Config) unsafeUnitReason() string {
	switch {
	case cfg.RequestLog:
		return "request-log must be false"
	case cfg.Debug:
		return "debug must be false"
	case cfg.RequestRetry != 0:
		return "request-retry must be 0"
	case cfg.MaxRetryCredentials != 1:
		return "max-retry-credentials must be 1"
	}
	alias := cfg.DPXContentAlias
	if !alias.Enabled {
		// A re-sign-only unit carries no binding and is not an alias daemon.
		return ""
	}
	switch {
	case alias.Principal == "":
		return "dpx-content-alias.principal is empty"
	case alias.SessionID == "":
		return "dpx-content-alias.session-id is empty"
	case alias.StoreDirectory == "":
		return "dpx-content-alias.store-directory is empty"
	case alias.AuthFileCount == DPXAuthDirUnreadable:
		return "auth-dir cannot be read"
	case alias.AuthFileCount > 1:
		return fmt.Sprintf("auth-dir holds %d credential files, a unit serves one login", alias.AuthFileCount)
	case cfg.Routing.PromptCachePolicy != "off":
		// Any other value (absent, a typo, "Off", shadow, enforce) would run the
		// prompt-cache resolver and write fingerprints of the PRE-alias payload.
		return `routing.prompt-cache-policy must be the literal "off"`
	}
	return ""
}

// EffectiveLanes is the lane set the gate enforces: Lanes when set, else the
// one-element set {Lane}, else nil (ungated legacy lab config).
func (c DPXContentAlias) EffectiveLanes() []string {
	if len(c.Lanes) > 0 {
		return c.Lanes
	}
	if c.Lane != "" {
		return []string{c.Lane}
	}
	return nil
}

// SnapshotAuthFiles records the number of `*.json` files directly under
// authDir (a leading `~` expands to the user's home; empty = DefaultAuthDir)
// into AuthFileCount. Called only for an alias-enabled config, so
// a non-alias deployment never touches its auth-dir at load (off = upstream).
func (c *DPXContentAlias) SnapshotAuthFiles(authDir string) {
	c.AuthFileCount = CountDPXAuthFiles(authDir)
}

// CountDPXAuthFiles returns the number of `*.json` entries directly under
// authDir, 0 when the directory does not exist yet, DPXAuthDirUnreadable on any
// other error.
func CountDPXAuthFiles(authDir string) int {
	dir := strings.TrimSpace(authDir)
	if dir == "" {
		dir = DefaultAuthDir
	}
	if strings.HasPrefix(dir, "~") {
		home, err := os.UserHomeDir()
		if err != nil {
			return DPXAuthDirUnreadable
		}
		rest := strings.TrimLeft(strings.TrimPrefix(dir, "~"), `/\`)
		if rest == "" {
			dir = home
		} else {
			dir = filepath.Join(home, rest)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		return DPXAuthDirUnreadable
	}
	n := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if strings.EqualFold(filepath.Ext(entry.Name()), ".json") {
			n++
		}
	}
	return n
}
