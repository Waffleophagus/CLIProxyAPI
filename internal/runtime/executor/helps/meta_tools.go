package helps

import (
	"fmt"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// InlineMetaToolRefs breaks local reference cycles in simple function schemas.
func InlineMetaToolRefs(body []byte) ([]byte, error) {
	var paths []string
	var collect func(gjson.Result, string)
	collect = func(tools gjson.Result, prefix string) {
		for i, tool := range tools.Array() {
			switch tool.Get("type").String() {
			case "namespace":
				collect(tool.Get("tools"), fmt.Sprintf("%s.%d.tools", prefix, i))
			case "function":
				params := tool.Get("parameters")
				if strings.Contains(params.Raw, `"$ref"`) && !hasMetaSchemaResources(params, true) {
					paths = append(paths, fmt.Sprintf("%s.%d.parameters", prefix, i))
				}
			}
		}
	}
	collect(gjson.GetBytes(body, "tools"), "tools")
	for _, path := range paths {
		raw := gjson.GetBytes(body, path).Raw
		inlined := util.InlineLocalRefs(raw)
		if inlined == raw {
			continue
		}
		updated, err := sjson.SetRawBytes(body, path, []byte(inlined))
		if err != nil {
			return body, fmt.Errorf("inline %s: %w", path, err)
		}
		body = updated
		if !strings.Contains(inlined, `"$ref"`) {
			for _, key := range []string{".$defs", ".definitions"} {
				updated, err = sjson.DeleteBytes(body, path+key)
				if err != nil {
					return body, fmt.Errorf("remove %s%s: %w", path, key, err)
				}
				body = updated
			}
		}
	}
	return body, nil
}

// Skip the whole tool rather than duplicating identifiers or changing reference scope.
// A root $id alone does not introduce a nested resource.
func hasMetaSchemaResources(node gjson.Result, root bool) bool {
	found := false
	node.ForEach(func(key, value gjson.Result) bool {
		switch key.String() {
		case "$id":
			found = !root && value.Type == gjson.String
		case "$anchor", "$dynamicAnchor", "$recursiveAnchor", "$dynamicRef", "$recursiveRef":
			found = true
		case "$ref":
			found = value.Type == gjson.String && !strings.HasPrefix(value.String(), "#/")
		}
		if !found && (value.IsObject() || value.IsArray()) {
			found = hasMetaSchemaResources(value, false)
		}
		return !found
	})
	return found
}

// SanitizeMetaWebSearchTools strips unsupported fields from web_search tool definitions
// for Meta Muse upstreams. Specifically, Meta rejects search_content_types when tool type
// is "web_search" (it is only accepted on "web_search_preview" tools).
func SanitizeMetaWebSearchTools(body []byte) []byte {
	tools := gjson.GetBytes(body, "tools")
	if !tools.Exists() || !tools.IsArray() {
		return body
	}
	var pathsToDelete []string
	tools.ForEach(func(index, tool gjson.Result) bool {
		if tool.Get("type").String() == "web_search" && tool.Get("search_content_types").Exists() {
			pathsToDelete = append(pathsToDelete, fmt.Sprintf("tools.%d.search_content_types", index.Int()))
		}
		if tool.Get("type").String() == "namespace" {
			subtools := tool.Get("tools")
			if subtools.Exists() && subtools.IsArray() {
				subtools.ForEach(func(subIndex, subtool gjson.Result) bool {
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
		return body
	}
	out := body
	for _, p := range pathsToDelete {
		if updated, errDel := sjson.DeleteBytes(out, p); errDel == nil {
			out = updated
		}
	}
	return out
}
