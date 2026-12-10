package executor

// fleetClaudePassthroughFirstPartyCompletion is the fleet seam over upstream
// 704d76b3 ("complete first-party headers, betas, and billing turn fields").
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
// Turning upstream's completion on for the fleet is this one line, with its own
// review and wire diff.
var fleetClaudePassthroughFirstPartyCompletion = false
