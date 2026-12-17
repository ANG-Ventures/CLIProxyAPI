package config

// DPXClaudeExtraModel is one account-only Claude model id a DPX unit's seat serves
// (t_4daada69: Mythos on the seats whose usage-registry row carries apx_extra_models).
// The Studio unit (claude-dpx dpx_unit.cpa_config) renders the list from that row; it is
// operator configuration, never caller metadata. ContextLength 0 keeps the template's.
type DPXClaudeExtraModel struct {
	ID            string `yaml:"id" json:"id"`
	ContextLength int    `yaml:"context-length,omitempty" json:"context-length,omitempty"`
}
