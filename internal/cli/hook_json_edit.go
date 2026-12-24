package cli

import (
	"bytes"
	"encoding/json"
	"errors"
)

// The caller proves ownership and supplies indices from the same snapshot.
// Each event is edited once. Editing a handler can leave user handlers in its
// group. Removing the last owned item also removes its empty event or group.
type hookJSONEdit struct {
	event          string
	group, handler int    // -1 appends a group or targets the entire group, respectively.
	value          []byte // nil removes the selected item.
}

func editHookJSON(data []byte, edits []hookJSONEdit, removeEmptyHooks bool) ([]byte, error) {
	if len(edits) == 0 {
		return data, nil
	}
	if len(data) == 0 {
		data = []byte("{}\n")
	}
	for _, edit := range edits {
		root, err := parseJSONC(data)
		if err != nil {
			return nil, err
		}
		hooks := root.keys["hooks"]
		var groups *jsoncNode
		if hooks != nil {
			groups = hooks.keys[edit.event]
		}
		if edit.group < 0 {
			parent, fragment := groups, edit.value
			if groups == nil {
				event, _ := json.Marshal(edit.event)
				fragment = append(append(event, ':', '['), fragment...)
				fragment = append(fragment, ']')
				parent = hooks
				if hooks == nil {
					fragment = append([]byte(`"hooks":{`), fragment...)
					fragment = append(fragment, '}')
					parent = root
				}
			}
			if len(parent.children) > 0 {
				fragment = append([]byte{','}, fragment...)
			}
			at := parent.end - 1
			data = spliceHookJSON(data, at, at, fragment)
			continue
		}
		if groups == nil || edit.group >= len(groups.children) {
			return nil, errors.New("hook group index unavailable")
		}
		parent, item := groups, groups.children[edit.group]
		if edit.handler >= 0 {
			handlers := item.keys["hooks"]
			if handlers == nil || edit.handler >= len(handlers.children) {
				return nil, errors.New("hook handler index unavailable")
			}
			if edit.value != nil || len(handlers.children) > 1 {
				parent, item = handlers, handlers.children[edit.handler]
			}
		}
		if edit.value != nil {
			data = spliceHookJSON(data, item.start, item.end, edit.value)
			continue
		}
		if parent == groups && len(groups.children) == 1 {
			parent, item = hooks, groups
			if removeEmptyHooks && len(hooks.children) == 1 {
				parent, item = root, hooks
			}
		}
		data = removeJSONChild(data, parent, item)
	}
	if !json.Valid(data) {
		return nil, errors.New("hook edit produced invalid JSON")
	}
	return data, nil
}

func spliceHookJSON(data []byte, start, end int, value []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(data) - (end - start) + len(value))
	out.Write(data[:start])
	out.Write(value)
	out.Write(data[end:])
	return out.Bytes()
}

func removeJSONChild(data []byte, parent, item *jsoncNode) []byte {
	// Drop the separator independently, preserving all surrounding trivia.
	for i, child := range parent.children {
		if child != item {
			continue
		}
		start, end := item.memberStart, item.end
		if i < len(parent.commas) {
			comma := parent.commas[i]
			data = spliceHookJSON(data, comma, comma+1, nil)
		} else if i > 0 {
			comma := parent.commas[i-1]
			data = spliceHookJSON(data, comma, comma+1, nil)
			start--
			end--
		}
		data = spliceHookJSON(data, start, end, nil)
		break
	}
	return data
}
