package ruler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strconv"

	"go.yaml.in/yaml/v2"
)

const (
	defaultMaxYAMLDepth = 128
	defaultMaxListDepth = 8
)

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

var typedListItemKind = map[string]string{
	"PodList":                "Pod",
	"DeploymentList":         "Deployment",
	"StatefulSetList":        "StatefulSet",
	"DaemonSetList":          "DaemonSet",
	"ReplicaSetList":         "ReplicaSet",
	"JobList":                "Job",
	"CronJobList":            "CronJob",
	"RoleBindingList":        "RoleBinding",
	"ClusterRoleBindingList": "ClusterRoleBinding",
}

// decodeManifestBytes decodes a single or multi-document YAML or JSON stream
// into individual normalized Kubernetes resource JSON payloads, expanding
// Kubernetes List and typed *List resources in source order.
func decodeManifestBytes(fileBytes []byte, emit func(jsonBytes []byte) error) error {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(fileBytes, utf8BOM))
	if len(trimmed) == 0 {
		return &InvalidInputError{}
	}

	var emitted int
	emitTracked := func(raw []byte) error {
		emitted++
		return emit(raw)
	}

	// If input begins with '{' or '[', try decoding as a single or concatenated
	// JSON stream first (e.g. `{"kind":"Pod"...}\n{"kind":"Pod"...}`).
	// If JSON decoding hits a syntax error (such as a YAML flow mapping or a
	// JSON document followed by `---` YAML), fall back to the streaming YAML
	// decoder without having emitted any partial results.
	if trimmed[0] == '{' || trimmed[0] == '[' {
		rawDocs, isJSONStream, err := tryDecodeJSONStream(trimmed)
		if err != nil {
			return err
		}
		if isJSONStream {
			for _, raw := range rawDocs {
				if err := emitJSONDocument(raw, 0, emitTracked); err != nil {
					return err
				}
			}
			if emitted == 0 {
				return &InvalidInputError{}
			}
			return nil
		}
	}

	dec := yaml.NewDecoder(bytes.NewReader(trimmed))
	for {
		var yamlDoc interface{}
		err := dec.Decode(&yamlDoc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if yamlDoc == nil {
			continue
		}

		jsonVal, err := toJSONCompatible(yamlDoc, 0, defaultMaxYAMLDepth)
		if err != nil {
			return err
		}
		if err := emitDecodedValue(jsonVal, 0, emitTracked); err != nil {
			return err
		}
	}

	if emitted == 0 {
		return &InvalidInputError{}
	}
	return nil
}

func tryDecodeJSONStream(data []byte) ([]json.RawMessage, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var docs []json.RawMessage

	for {
		var raw json.RawMessage
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			return docs, true, nil
		}
		if err != nil {
			// Fall back to YAML streaming decoder on JSON syntax errors
			// (e.g. YAML flow mappings or JSON followed by `---` YAML docs).
			var syntaxErr *json.SyntaxError
			if errors.As(err, &syntaxErr) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, false, nil
			}
			return nil, false, err
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		docs = append(docs, trimmed)
	}
}

func emitJSONDocument(raw json.RawMessage, listDepth int, emit func([]byte) error) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}

	// Only JSON objects can be Kubernetes List / *List envelopes.
	// Decode into a map rather than a struct so Go's case-insensitive struct
	// field matching cannot allow a shadowed key (e.g. "Items" or "Kind") to
	// hide the real Kubernetes "items" or "kind" field.
	if trimmed[0] == '{' {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &fields); err == nil {
			var kind string
			if rawKind, ok := fields["kind"]; ok && json.Unmarshal(rawKind, &kind) == nil && isExpandableListKind(kind) {
				var apiVersion string
				if rawVer, ok := fields["apiVersion"]; ok {
					_ = json.Unmarshal(rawVer, &apiVersion)
				}
				return expandJSONList(apiVersion, kind, fields["items"], listDepth, emit)
			}
		}
	}

	return emit(trimmed)
}

func expandJSONList(apiVersion, kind string, rawItems json.RawMessage, listDepth int, emit func([]byte) error) error {
	if listDepth >= defaultMaxListDepth {
		return fmt.Errorf("maximum List nesting depth (%d) exceeded", defaultMaxListDepth)
	}

	trimmedItems := bytes.TrimSpace(rawItems)
	if len(trimmedItems) == 0 || bytes.Equal(trimmedItems, []byte("null")) {
		return nil
	}

	var items []json.RawMessage
	if err := json.Unmarshal(trimmedItems, &items); err != nil {
		return fmt.Errorf("invalid %s: items must be a sequence", kind)
	}

	expectedItemKind := typedListItemKind[kind]
	for _, rawItem := range items {
		itemTrimmed := bytes.TrimSpace(rawItem)
		if len(itemTrimmed) == 0 || itemTrimmed[0] != '{' {
			return fmt.Errorf("invalid %s item: expected object", kind)
		}

		// Decode with UseNumber to preserve integer precision if we need to
		// inspect/backfill kind or apiVersion on typed lists.
		dec := json.NewDecoder(bytes.NewReader(itemTrimmed))
		dec.UseNumber()
		var itemObj map[string]interface{}
		if err := dec.Decode(&itemObj); err != nil {
			return fmt.Errorf("invalid %s item: %w", kind, err)
		}

		if expectedItemKind != "" {
			if err := applyTypedListDefaults(itemObj, expectedItemKind, apiVersion); err != nil {
				return err
			}
			itemBytes, err := json.Marshal(itemObj)
			if err != nil {
				return err
			}
			if err := emitJSONDocument(itemBytes, listDepth+1, emit); err != nil {
				return err
			}
			continue
		}

		if err := emitJSONDocument(itemTrimmed, listDepth+1, emit); err != nil {
			return err
		}
	}

	return nil
}

func emitDecodedValue(val interface{}, listDepth int, emit func([]byte) error) error {
	if val == nil {
		return nil
	}

	if obj, ok := val.(map[string]interface{}); ok {
		if kind, ok := obj["kind"].(string); ok && isExpandableListKind(kind) {
			return expandMapList(obj, kind, listDepth, emit)
		}
	}

	data, err := json.Marshal(val)
	if err != nil {
		return err
	}
	return emit(data)
}

func expandMapList(obj map[string]interface{}, kind string, listDepth int, emit func([]byte) error) error {
	if listDepth >= defaultMaxListDepth {
		return fmt.Errorf("maximum List nesting depth (%d) exceeded", defaultMaxListDepth)
	}

	rawItems, exists := obj["items"]
	if !exists || rawItems == nil {
		return nil
	}

	items, ok := rawItems.([]interface{})
	if !ok {
		return fmt.Errorf("invalid %s: items must be a sequence", kind)
	}

	apiVersion, _ := obj["apiVersion"].(string)
	expectedItemKind := typedListItemKind[kind]

	for _, item := range items {
		itemObj, ok := item.(map[string]interface{})
		if !ok {
			return fmt.Errorf("invalid %s item: expected object", kind)
		}
		if expectedItemKind != "" {
			if err := applyTypedListDefaults(itemObj, expectedItemKind, apiVersion); err != nil {
				return err
			}
		}
		if err := emitDecodedValue(itemObj, listDepth+1, emit); err != nil {
			return err
		}
	}

	return nil
}

func isExpandableListKind(kind string) bool {
	if kind == "List" {
		return true
	}
	_, ok := typedListItemKind[kind]
	return ok
}

func applyTypedListDefaults(itemObj map[string]interface{}, expectedKind, listAPIVersion string) error {
	if existingKind, exists := itemObj["kind"]; exists && existingKind != nil {
		kindStr, ok := existingKind.(string)
		if !ok || (kindStr != "" && kindStr != expectedKind) {
			return fmt.Errorf("conflicting item kind %v in %sList", existingKind, expectedKind)
		}
		if kindStr == "" {
			itemObj["kind"] = expectedKind
		}
	} else {
		itemObj["kind"] = expectedKind
	}

	if existingVer, exists := itemObj["apiVersion"]; !exists || existingVer == nil || existingVer == "" {
		if listAPIVersion != "" {
			itemObj["apiVersion"] = listAPIVersion
		}
	}

	return nil
}

func toJSONCompatible(yamlObj interface{}, depth, maxDepth int) (interface{}, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("maximum YAML nesting depth (%d) exceeded", maxDepth)
	}

	switch typed := yamlObj.(type) {
	case map[interface{}]interface{}:
		strMap := make(map[string]interface{}, len(typed))
		for k, v := range typed {
			keyString, err := yamlKeyToString(k, v)
			if err != nil {
				return nil, err
			}
			if _, exists := strMap[keyString]; exists {
				return nil, fmt.Errorf("duplicate key %q after string conversion", keyString)
			}
			convertedVal, err := toJSONCompatible(v, depth+1, maxDepth)
			if err != nil {
				return nil, err
			}
			strMap[keyString] = convertedVal
		}
		return strMap, nil
	case map[string]interface{}:
		strMap := make(map[string]interface{}, len(typed))
		for k, v := range typed {
			convertedVal, err := toJSONCompatible(v, depth+1, maxDepth)
			if err != nil {
				return nil, err
			}
			strMap[k] = convertedVal
		}
		return strMap, nil
	case []interface{}:
		arr := make([]interface{}, len(typed))
		for i, v := range typed {
			convertedVal, err := toJSONCompatible(v, depth+1, maxDepth)
			if err != nil {
				return nil, err
			}
			arr[i] = convertedVal
		}
		return arr, nil
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) {
			return nil, fmt.Errorf("unsupported non-finite float value: %v", typed)
		}
		return typed, nil
	default:
		return typed, nil
	}
}

func yamlKeyToString(k, v interface{}) (string, error) {
	switch typedKey := k.(type) {
	case string:
		return typedKey, nil
	case int:
		return strconv.Itoa(typedKey), nil
	case int64:
		return strconv.FormatInt(typedKey, 10), nil
	case uint64:
		return strconv.FormatUint(typedKey, 10), nil
	case float64:
		s := strconv.FormatFloat(typedKey, 'g', -1, 64)
		switch s {
		case "+Inf":
			return ".inf", nil
		case "-Inf":
			return "-.inf", nil
		case "NaN":
			return ".nan", nil
		}
		return s, nil
	case bool:
		if typedKey {
			return "true", nil
		}
		return "false", nil
	default:
		return "", fmt.Errorf("unsupported map key of type: %s, key: %+#v, value: %+#v",
			reflect.TypeOf(k), k, v)
	}
}
