package helps

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// SanitizeMetaWebSearchTools strips unsupported fields from web_search tool definitions
// for Meta Muse upstreams. Specifically, Meta rejects search_content_types when tool type
// is "web_search" (it is only accepted on "web_search_preview" tools).
func SanitizeMetaWebSearchTools(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	doc := ojson.NewDoc(body)
	if !SanitizeMetaWebSearchToolsDoc(doc) {
		return body
	}
	return doc.Bytes()
}

// SanitizeMetaWebSearchToolsDoc strips unsupported fields from web_search tool definitions
// in place on doc for Meta Muse upstreams.
func SanitizeMetaWebSearchToolsDoc(doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	tools := doc.Get("tools")
	if !tools.Exists() || !tools.IsArray() {
		return false
	}
	var pathsToDelete []string
	tools.ForEach(func(index, tool ojson.Result) bool {
		if tool.Get("type").String() == "web_search" && tool.Get("search_content_types").Exists() {
			pathsToDelete = append(pathsToDelete, fmt.Sprintf("tools.%d.search_content_types", index.Int()))
		}
		if tool.Get("type").String() == "namespace" {
			subtools := tool.Get("tools")
			if subtools.Exists() && subtools.IsArray() {
				subtools.ForEach(func(subIndex, subtool ojson.Result) bool {
					if subtool.Get("type").String() == "web_search" && subtool.Get("search_content_types").Exists() {
						pathsToDelete = append(pathsToDelete, fmt.Sprintf("tools.%d.tools.%d.search_content_types", index.Int(), subIndex.Int()))
					}
					return true
				})
			}
		}
		return true
	})
	if len(pathsToDelete) == 0 {
		return false
	}
	modified := false
	for _, p := range pathsToDelete {
		if errDel := doc.Delete(p); errDel == nil {
			modified = true
		}
	}
	return modified
}

// PromoteMetaAdditionalTools moves Responses Lite tool declarations from
// input[].additional_tools items to the top-level tools array because Meta
// rejects additional_tools input items outright (400 "`input[N]` did not
// match any supported type"). Declarations are deduplicated by tool name
// with first-wins precedence so top-level tools remain authoritative over
// historical additional_tools copies, mirroring promoteXAIAdditionalTools.
func PromoteMetaAdditionalTools(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	doc := ojson.NewDoc(body)
	if !PromoteMetaAdditionalToolsDoc(doc) {
		return body
	}
	return doc.Bytes()
}

// PromoteMetaAdditionalToolsDoc is the ojson.Doc counterpart of
// PromoteMetaAdditionalTools.
func PromoteMetaAdditionalToolsDoc(doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	input := doc.Get("input")
	if !input.IsArray() {
		return false
	}
	var remaining []string
	var promoted []ojson.Result
	found := false
	for _, item := range input.Array() {
		if item.Get("type").String() != "additional_tools" {
			remaining = append(remaining, item.Raw)
			continue
		}
		found = true
		promoted = append(promoted, item.Get("tools").Array()...)
	}
	if !found {
		return false
	}

	seenNames := make(map[string]struct{})
	var toolRaws []string
	appendTool := func(tool ojson.Result) {
		if name := metaPromotedToolName(tool); name != "" {
			if _, exists := seenNames[name]; exists {
				return
			}
			seenNames[name] = struct{}{}
		}
		toolRaws = append(toolRaws, tool.Raw)
	}
	if tools := doc.Get("tools"); tools.IsArray() {
		for _, tool := range tools.Array() {
			appendTool(tool)
		}
	}
	for _, tool := range promoted {
		appendTool(tool)
	}

	if errSet := doc.SetRawBytes("input", []byte("["+strings.Join(remaining, ",")+"]")); errSet != nil {
		return false
	}
	if len(toolRaws) > 0 {
		if errSet := doc.SetRawBytes("tools", []byte("["+strings.Join(toolRaws, ",")+"]")); errSet != nil {
			return false
		}
	}
	return true
}

// metaPromotedToolName returns the dedupe key for a promoted tool
// declaration: its name for function, custom, and namespace tools. Hosted
// tools without such a name return "" and are never deduplicated.
func metaPromotedToolName(tool ojson.Result) string {
	switch strings.TrimSpace(tool.Get("type").String()) {
	case "function", "custom", "namespace":
		return strings.TrimSpace(tool.Get("name").String())
	default:
		return ""
	}
}

// metaToolSchemaKeywordDenylist lists JSON Schema keywords Meta rejects in
// tool schemas. Add a keyword here to cover future rejections of this class.
var metaToolSchemaKeywordDenylist = map[string]struct{}{
	"pattern": {},
}

// StripMetaToolSchemaKeywords removes denylisted keywords (initially
// "pattern") from every tool schema (input_schema / parameters) recursively.
// Missing or malformed tools/schemas are a no-op.
func StripMetaToolSchemaKeywords(body []byte) []byte {
	tools := ojson.GetBytes(body, "tools")
	if !tools.Exists() || !tools.IsArray() {
		return body
	}
	out := body
	tools.ForEach(func(index, tool ojson.Result) bool {
		if !tool.IsObject() {
			return true
		}
		var decoded any
		if errUnmarshal := json.Unmarshal([]byte(tool.Raw), &decoded); errUnmarshal != nil {
			return true
		}
		if !stripMetaSchemasInValue(decoded) {
			return true
		}
		encoded, errMarshal := json.Marshal(decoded)
		if errMarshal != nil {
			return true
		}
		if updated, errSet := ojson.SetRawBytes(out, fmt.Sprintf("tools.%d", index.Int()), encoded); errSet == nil {
			out = updated
		}
		return true
	})
	return out
}

// StripMetaToolSchemaKeywordsDoc is the ojson.Doc counterpart of
// StripMetaToolSchemaKeywords.
func StripMetaToolSchemaKeywordsDoc(doc *ojson.Doc) {
	if doc == nil {
		return
	}
	updated := StripMetaToolSchemaKeywords(doc.Bytes())
	if !bytes.Equal(updated, doc.Bytes()) {
		*doc = *ojson.NewDoc(updated)
	}
}

// stripMetaSchemasInValue finds input_schema/parameters subtrees (including
// namespace-nested tools) and strips denylisted keywords inside them.
func stripMetaSchemasInValue(value any) bool {
	changed := false
	switch node := value.(type) {
	case map[string]any:
		for _, schemaKey := range []string{"input_schema", "parameters"} {
			if schema, ok := node[schemaKey]; ok && stripMetaSchemaKeywords(schema) {
				changed = true
			}
		}
		for _, child := range node {
			if stripMetaSchemasInValue(child) {
				changed = true
			}
		}
	case []any:
		for _, child := range node {
			if stripMetaSchemasInValue(child) {
				changed = true
			}
		}
	}
	return changed
}

// stripMetaSchemaKeywords deletes denylisted keys from a schema recursively.
// Keys under properties-like maps are argument names, not keywords, so only
// their values are descended into.
func stripMetaSchemaKeywords(value any) bool {
	changed := false
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			if _, denied := metaToolSchemaKeywordDenylist[key]; denied {
				delete(node, key)
				changed = true
				continue
			}
			switch key {
			case "properties", "patternProperties", "$defs", "definitions":
				if named, ok := child.(map[string]any); ok {
					for _, subSchema := range named {
						if stripMetaSchemaKeywords(subSchema) {
							changed = true
						}
					}
				}
			default:
				if stripMetaSchemaKeywords(child) {
					changed = true
				}
			}
		}
	case []any:
		for _, child := range node {
			if stripMetaSchemaKeywords(child) {
				changed = true
			}
		}
	}
	return changed
}
