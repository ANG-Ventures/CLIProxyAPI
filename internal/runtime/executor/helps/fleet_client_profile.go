package helps

// FleetClientProfile is the fleet's one record of the Claude Code version it
// sends as and of where the fleet's wire differs from upstream for it. When the
// pin moves, check every field against a capture of the new CLI and delete the
// ones it no longer needs. Read-only outside tests.
//
// TLS is not listed: a genuine 2.1.354 ClientHello offers upstream's
// signature_algorithms, so the fleet's edits for 2.1.290 are gone (t_b6cdd01d).
var FleetClientProfile = struct {
	// ClaudeCodeVersion is the fleet CLI pin (hermes-home
	// config/claude-fingerprint-pin.json cc_version). It is not sent: the version
	// on the wire is the caller's, or the unit's claude-header-defaults.
	ClaudeCodeVersion string

	// PassthroughFirstPartyCompletion is the fleet seam over upstream 704d76b3
	// ("complete first-party headers, betas, and billing turn fields").
	//
	// When false (the fleet default), a confirmed Claude Code request that CPA
	// forwards uncloaked to api.anthropic.com keeps the v8.1.8 wire: CPA does not
	// synthesise cc_prompt_id / cc_prompt_index / cc_turn_index / cc_turn_origin,
	// the X-Claude-Code-Prompt-Id / Request-Class / Sandy-Plover headers, the
	// tool-provenance or cache-diagnosis betas, or the diagnostics body field.
	// Whatever the caller itself sent is forwarded unchanged. A stateless proxy
	// cannot know first-party session state, and a wrong value is worse than an
	// absent one (operator ruling on CLIProxyAPI#16, t_1913da66).
	//
	// Cloaked requests are not the fleet path and keep upstream behaviour.
	// Turning upstream's completion on for the fleet is this one line, with its
	// own review and wire diff.
	PassthroughFirstPartyCompletion bool

	// KeepUserIDExtras is the fleet seam over upstream 1fb379b7f, which drops
	// every caller key in metadata.user_id except parent_session_id. True (the
	// fleet default) keeps INV-M1: a key CPA does not own is forwarded unchanged
	// (t_5c5ebc62; TestDPXOAuthUserIDIsCredentialIdentity). False is upstream's
	// filter.
	KeepUserIDExtras bool
}{
	ClaudeCodeVersion:               "2.1.354",
	PassthroughFirstPartyCompletion: false,
	KeepUserIDExtras:                true,
}
