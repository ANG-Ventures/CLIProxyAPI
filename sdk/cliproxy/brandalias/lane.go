package brandalias

import "strings"

// metaAffinityProvider is the metadata key the host publishes the selected
// login's provider under on every after-auth intercept request
// (sdk/cliproxy/executor SessionAffinityProviderMetadataKey, set by
// WithSelectedProvider).
const metaAffinityProvider = "session_affinity_provider"

// Route is where an after-auth request is bound for, and how that was decided.
type Route struct {
	// Lane is the raw executor lane; "" means pass-through, and Reason says why.
	Lane   string
	Reason string
	// Provider is the provider the host selected; "" when it named none.
	Provider string
	// FromFormat reports that Provider did not decide the route (absent, or not
	// in the policy table), so the wire format did.
	FromFormat bool
}

// Reported tells whether the policy has no verdict for this destination, so
// passing it through needs someone to look at it.
func (r Route) Reported() bool {
	return r.Reason == ReasonProviderUnlisted || r.Reason == ReasonProviderUnknown
}

// ResolveLane names the lane of a request from the selected provider. Only when
// the provider is absent or unlisted does the wire format (toFormat) decide:
// antigravity, claude and gemini name their lane; openai and codex are shared by
// several vendors and never do.
func ResolveLane(toFormat string, metadata map[string]any) Route {
	r := Route{Provider: selectedProvider(metadata)}
	if lane := canonicalLane(r.Provider); isPolicyLane(lane) {
		r.Lane = lane
		return r
	}
	if relayProviders[r.Provider] {
		r.Reason = ReasonOpenAITargetSkipped
		return r
	}
	r.FromFormat = true
	format := strings.ToLower(strings.TrimSpace(toFormat))
	switch {
	case format == "antigravity" || format == "claude" || format == "gemini":
		r.Lane = format
	case format == "":
		r.Reason = ReasonToFormatUnset
	case r.Provider != "":
		r.Reason = ReasonProviderUnlisted
	case format == "codex":
		// codex or xai: both OFF by policy.
		r.Reason = ReasonPolicyException
	case format == "openai":
		r.Reason = ReasonProviderUnknown
	default:
		r.Reason = ReasonUnknownLane
	}
	return r
}

// selectedProvider reads the provider from the host metadata. "mixed" and "home"
// are selection pools, not providers: a host that does not publish the selected
// provider leaves them in the key.
func selectedProvider(metadata map[string]any) string {
	provider, _ := metadata[metaAffinityProvider].(string)
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "mixed" || provider == "home" {
		return ""
	}
	return provider
}
