package fleet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefinitionEdit changes parts of an agent or routine file and leaves the rest as written.
type DefinitionEdit struct {
	// Set holds new values by frontmatter key. A null removes the key, which brings back its default.
	// An object changes only the keys it names.
	Set          map[string]json.RawMessage `json:"set,omitempty"`
	Instructions *string                    `json:"instructions,omitempty"`
	// ExpectedInstructions refuses new instructions when the old ones no longer have this revision.
	ExpectedInstructions *Revision `json:"expected_instructions,omitempty"`
}

// ApplyDefinitionEdit returns raw with the edit applied. Comments and unknown keys survive, which
// rendering the parsed definition again would lose. The caller validates the result.
func ApplyDefinitionEdit[Meta AgentMeta | RoutineMeta](raw string, edit DefinitionEdit) (string, error) {
	trimmed := strings.ReplaceAll(strings.TrimPrefix(raw, "\ufeff"), "\r\n", "\n")
	rest, found := strings.CutPrefix(trimmed, "---\n")
	if !found {
		return "", ConfigErr("missing YAML frontmatter starting with '---'")
	}
	frontmatter, body, err := splitFrontmatter(rest, "definition")
	if err != nil {
		return "", err
	}
	if len(edit.Set) > 0 {
		if frontmatter, err = editFrontmatter[Meta](frontmatter, edit.Set); err != nil {
			return "", err
		}
	}
	if edit.Instructions != nil {
		if edit.ExpectedInstructions != nil {
			if err := CheckRevision(*edit.ExpectedInstructions, RevisionOf(strings.TrimSpace(body))); err != nil {
				return "", err
			}
		}
		body = "\n" + strings.TrimSpace(*edit.Instructions) + "\n"
	}
	return "---\n" + frontmatter + "---\n" + body, nil
}

func editFrontmatter[Meta AgentMeta | RoutineMeta](frontmatter string, set map[string]json.RawMessage) (string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(frontmatter), &doc); err != nil {
		return "", ConfigErr(fmt.Sprintf("invalid YAML frontmatter: %v", err))
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return "", ConfigErr("frontmatter must be a mapping")
	}
	// In order, so adding several keys at once always writes the same file.
	for _, key := range slices.Sorted(maps.Keys(set)) {
		if key == "name" || !hasYAMLKey(reflect.TypeFor[Meta](), key) {
			return "", InvalidInput(fmt.Sprintf("'%s' is not a setting that can be changed", key))
		}
		dec := json.NewDecoder(bytes.NewReader(set[key]))
		dec.UseNumber()
		var value any
		if err := dec.Decode(&value); err != nil {
			return "", InvalidInput(fmt.Sprintf("invalid value for '%s': %v", key, err))
		}
		if err := setYAML(doc.Content[0], key, value); err != nil {
			return "", err
		}
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return "", ConfigErr(fmt.Sprintf("serializing frontmatter: %v", err))
	}
	if err := enc.Close(); err != nil {
		return "", ConfigErr(fmt.Sprintf("serializing frontmatter: %v", err))
	}
	return out.String(), nil
}

func hasYAMLKey(meta reflect.Type, key string) bool {
	for field := range meta.Fields() {
		if name, _, _ := strings.Cut(field.Tag.Get("yaml"), ","); name == key {
			return true
		}
	}
	return false
}

func setYAML(mapping *yaml.Node, key string, value any) error {
	at := -1
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			at = i
		}
	}
	if value == nil {
		if at >= 0 {
			keepComments(mapping, at)
			mapping.Content = slices.Delete(mapping.Content, at, at+2)
		}
		return nil
	}
	if nested, ok := value.(map[string]any); ok {
		target := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		if at >= 0 && mapping.Content[at+1].Kind == yaml.MappingNode {
			target = mapping.Content[at+1]
			// An empty map is written as {}, which would keep new keys on one line.
			target.Style = 0
		}
		for _, name := range slices.Sorted(maps.Keys(nested)) {
			if err := setYAML(target, name, nested[name]); err != nil {
				return err
			}
		}
		return putYAML(mapping, key, at, target)
	}
	var node yaml.Node
	if err := node.Encode(plainNumbers(value)); err != nil {
		return InvalidInput(fmt.Sprintf("invalid value for '%s': %v", key, err))
	}
	if at >= 0 {
		was := mapping.Content[at+1]
		node.HeadComment, node.LineComment, node.FootComment = was.HeadComment, was.LineComment, was.FootComment
		keepItems(was, &node)
	}
	return putYAML(mapping, key, at, &node)
}

// keepComments moves what's written around a key that's about to go to the key after it, or before it
// at the end. It can be about the whole file.
func keepComments(mapping *yaml.Node, at int) {
	key := mapping.Content[at]
	join := func(parts ...string) string {
		return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), "\n")
	}
	if at+2 < len(mapping.Content) {
		next := mapping.Content[at+2]
		next.HeadComment = join(key.HeadComment, key.FootComment, next.HeadComment)
	} else if at >= 2 {
		last := mapping.Content[at-2]
		last.FootComment = join(last.FootComment, key.HeadComment, key.FootComment)
	}
}

// keepItems reuses the lines of a list that are still in it, since each can have a comment.
func keepItems(was, now *yaml.Node) {
	if was.Kind != yaml.SequenceNode || now.Kind != yaml.SequenceNode {
		return
	}
	for i, item := range now.Content {
		at := slices.IndexFunc(was.Content, func(old *yaml.Node) bool {
			return old.Kind == yaml.ScalarNode && item.Kind == yaml.ScalarNode && old.Value == item.Value
		})
		if at >= 0 {
			now.Content[i] = was.Content[at]
		}
	}
}

func putYAML(mapping *yaml.Node, key string, at int, value *yaml.Node) error {
	if at >= 0 {
		mapping.Content[at+1] = value
		return nil
	}
	var name yaml.Node
	if err := name.Encode(key); err != nil {
		return InvalidInput(fmt.Sprintf("invalid key '%s': %v", key, err))
	}
	mapping.Content = append(mapping.Content, &name, value)
	return nil
}

// plainNumbers keeps whole numbers whole, since YAML would write a large float with an exponent.
func plainNumbers(value any) any {
	switch v := value.(type) {
	case json.Number:
		if whole, err := v.Int64(); err == nil {
			return whole
		}
		if number, err := v.Float64(); err == nil {
			return number
		}
		return v.String()
	case []any:
		for i := range v {
			v[i] = plainNumbers(v[i])
		}
	}
	return value
}
