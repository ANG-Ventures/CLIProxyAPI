package contentalias

import "strings"

// Raw tool names (t_d95416af). With Session.RawToolNames the tool-name and
// property-key slots of this package are off: tools[], tool_choice, tool_use,
// tool_reference and schema keys go out as the caller sent them and come back
// as the model wrote them. Prose, descriptions and tool_use input VALUES are
// aliased exactly as before. See CONTENTALIAS.md "Raw tool names".

// declareRaw registers a declared tool under its own name, with no schema map,
// so the response path finds it and restores only the prose in its input.
func (m *RequestMap) declareRaw(st *state, tool *node, name string, edits *[]edit) error {
	m.allowed[name] = true
	m.reverse[name] = name
	if err := schemaProse(tool.get("input_schema"), st.encodeText, edits); err != nil {
		return err
	}
	return textEdit(tool.get("description"), st.encodeText, edits)
}

// schemaProse encodes the description and title of every schema node under n.
// It renames nothing, so it needs none of compileSchema's refusals. Literal
// values are data, not prose, and stay as sent.
func schemaProse(n *node, encode func(string) (string, error), edits *[]edit) error {
	if n == nil {
		return nil
	}
	for _, item := range n.items {
		if err := schemaProse(item, encode, edits); err != nil {
			return err
		}
	}
	for _, key := range []string{"description", "title"} {
		if err := textEdit(n.get(key), encode, edits); err != nil {
			return err
		}
	}
	for _, f := range n.fields {
		children := []*node{f.value}
		switch f.key.text {
		case "const", "enum", "default", "example", "examples":
			continue
		case "properties", "patternProperties", "dependentSchemas", "dependencies", "$defs", "definitions":
			// Keyed by name: a property called "description" or "default" is a schema.
			// A dependencies entry may also be an array of names, which holds no prose.
			children = children[:0]
			for _, member := range f.value.fields {
				children = append(children, member.value)
			}
		}
		for _, child := range children {
			if err := schemaProse(child, encode, edits); err != nil {
				return err
			}
		}
	}
	return nil
}

// nameAlias reports whether a symbol is a tool or property alias. In raw mode
// this process mints none, so one in response prose was copied from a
// transcript written while names were aliased: it is text, not a fault.
func nameAlias(symbol string) bool {
	return strings.HasPrefix(symbol, "dpx_v1_t_") || strings.HasPrefix(symbol, "dpx_v1_p_")
}
