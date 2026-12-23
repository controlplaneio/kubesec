package ruler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v2"
)

const (
	defaultMaxYAMLDepth        = 128
	defaultMaxListDepth        = 8
	listEnvelopeBudgetHeadroom = 4096
)

// InputLimitError is returned when an input stream exceeds a configured
// decoding or expansion resource budget.
type InputLimitError struct {
	Reason string
}

func (e *InputLimitError) Error() string {
	return e.Reason
}

// DecodeLimits bounds decoding and List expansion work for a single scan.
// Zero values mean unlimited for count/byte budgets, or safe defaults for
// recursion depth limits.
type DecodeLimits struct {
	MaxDocuments int
	MaxResources int
	MaxYAMLDepth int
	MaxListDepth int
	MaxJSONBytes int64
}

func (l DecodeLimits) effectiveYAMLDepth() int {
	if l.MaxYAMLDepth > 0 {
		return l.MaxYAMLDepth
	}
	return defaultMaxYAMLDepth
}

func (l DecodeLimits) effectiveListDepth() int {
	if l.MaxListDepth > 0 {
		return l.MaxListDepth
	}
	return defaultMaxListDepth
}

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
func decodeManifestBytes(ctx context.Context, fileBytes []byte, limits DecodeLimits, emit func(jsonBytes []byte) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	trimmed := bytes.TrimSpace(bytes.TrimPrefix(fileBytes, utf8BOM))
	if len(trimmed) == 0 {
		return &InvalidInputError{}
	}

	var emitted int
	var emittedJSONBytes int64
	remainingJSONBytes := func() int64 {
		if limits.MaxJSONBytes <= 0 {
			return 0
		}
		return limits.MaxJSONBytes - emittedJSONBytes
	}
	emitTracked := func(raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		emitted++
		if limits.MaxResources > 0 && emitted > limits.MaxResources {
			return &InputLimitError{
				Reason: fmt.Sprintf("maximum resource count (%d) exceeded", limits.MaxResources),
			}
		}
		emittedJSONBytes += int64(len(raw))
		if limits.MaxJSONBytes > 0 && emittedJSONBytes > limits.MaxJSONBytes {
			return &InputLimitError{
				Reason: fmt.Sprintf("maximum decoded JSON size (%d bytes) exceeded", limits.MaxJSONBytes),
			}
		}
		return emit(raw)
	}

	// If input begins with '{' or '[', try decoding as a single or concatenated
	// JSON stream first (e.g. `{"kind":"Pod"...}\n{"kind":"Pod"...}`).
	// If JSON decoding hits a syntax error (such as a YAML flow mapping or a
	// JSON document followed by `---` YAML), fall back to the streaming YAML
	// decoder without having emitted any partial results.
	if trimmed[0] == '{' || trimmed[0] == '[' {
		rawDocs, isJSONStream, err := tryDecodeJSONStream(ctx, trimmed, limits)
		if err != nil {
			return err
		}
		if isJSONStream {
			for _, raw := range rawDocs {
				if err := emitJSONDocument(ctx, raw, 0, limits, remainingJSONBytes, emitTracked); err != nil {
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
	var docCount int
	maxYAMLDepth := limits.effectiveYAMLDepth()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		var yamlDoc interface{}
		err := dec.Decode(&yamlDoc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}

		docCount++
		if limits.MaxDocuments > 0 && docCount > limits.MaxDocuments {
			return &InputLimitError{
				Reason: fmt.Sprintf("maximum document count (%d) exceeded", limits.MaxDocuments),
			}
		}

		if yamlDoc == nil {
			continue
		}

		var est *jsonSizeEstimator
		if limits.MaxJSONBytes > 0 {
			rem := remainingJSONBytes()
			if rem < 0 {
				return &InputLimitError{
					Reason: fmt.Sprintf("maximum decoded JSON size (%d bytes) exceeded", limits.MaxJSONBytes),
				}
			}
			est = &jsonSizeEstimator{
				budget:    rem + listEnvelopeBudgetHeadroom,
				hardLimit: limits.MaxJSONBytes,
			}
		}

		jsonVal, err := toJSONCompatible(ctx, yamlDoc, 0, maxYAMLDepth, est)
		if err != nil {
			return err
		}
		if err := emitDecodedValue(ctx, jsonVal, 0, limits, remainingJSONBytes, emitTracked); err != nil {
			return err
		}
	}

	if emitted == 0 {
		return &InvalidInputError{}
	}
	return nil
}

func tryDecodeJSONStream(ctx context.Context, data []byte, limits DecodeLimits) ([]json.RawMessage, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	maxDepth := limits.effectiveYAMLDepth()
	var docs []json.RawMessage
	var docCount int

	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}

		var raw json.RawMessage
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			return docs, true, nil
		}
		if err != nil {
			var syntaxErr *json.SyntaxError
			if errors.As(err, &syntaxErr) {
				if strings.Contains(syntaxErr.Error(), "exceeded max depth") {
					if depthErr := checkJSONDepth(data, maxDepth); depthErr != nil {
						return nil, false, depthErr
					}
				}
				return nil, false, nil
			}
			// Fall back to YAML streaming decoder on JSON syntax errors
			// (e.g. YAML flow mappings or JSON followed by `---` YAML docs).
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, false, nil
			}
			return nil, false, err
		}

		docCount++
		if limits.MaxDocuments > 0 && docCount > limits.MaxDocuments {
			return nil, false, &InputLimitError{
				Reason: fmt.Sprintf("maximum document count (%d) exceeded", limits.MaxDocuments),
			}
		}

		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		if err := checkJSONDepth(trimmed, maxDepth); err != nil {
			return nil, false, err
		}
		docs = append(docs, trimmed)
	}
}

func checkJSONDepth(data []byte, maxDepth int) error {
	if maxDepth <= 0 {
		return nil
	}
	var depth int
	inString := false
	escaped := false
	for _, b := range data {
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if b == '\\' {
				escaped = true
			} else if b == '"' {
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '{', '[':
			depth++
			if depth > maxDepth {
				return &InputLimitError{
					Reason: fmt.Sprintf("maximum nesting depth (%d) exceeded", maxDepth),
				}
			}
		case '}', ']':
			if depth > 0 {
				depth--
			}
		}
	}
	return nil
}

func emitJSONDocument(ctx context.Context, raw json.RawMessage, listDepth int, limits DecodeLimits, remainingJSONBytes func() int64, emit func([]byte) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}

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
				return expandJSONList(ctx, apiVersion, kind, fields["items"], listDepth, limits, remainingJSONBytes, emit)
			}
		}
	}

	return emit(trimmed)
}

func expandJSONList(ctx context.Context, apiVersion, kind string, rawItems json.RawMessage, listDepth int, limits DecodeLimits, remainingJSONBytes func() int64, emit func([]byte) error) error {
	maxListDepth := limits.effectiveListDepth()
	if listDepth >= maxListDepth {
		return &InputLimitError{
			Reason: fmt.Sprintf("maximum List nesting depth (%d) exceeded", maxListDepth),
		}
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
		if err := ctx.Err(); err != nil {
			return err
		}

		itemTrimmed := bytes.TrimSpace(rawItem)
		if len(itemTrimmed) == 0 || itemTrimmed[0] != '{' {
			return fmt.Errorf("invalid %s item: expected object", kind)
		}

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
			itemBytes, err := marshalBoundedJSON(itemObj, remainingJSONBytes(), limits.MaxJSONBytes)
			if err != nil {
				return err
			}
			if err := emitJSONDocument(ctx, itemBytes, listDepth+1, limits, remainingJSONBytes, emit); err != nil {
				return err
			}
			continue
		}

		if err := emitJSONDocument(ctx, itemTrimmed, listDepth+1, limits, remainingJSONBytes, emit); err != nil {
			return err
		}
	}

	return nil
}

func emitDecodedValue(ctx context.Context, val interface{}, listDepth int, limits DecodeLimits, remainingJSONBytes func() int64, emit func([]byte) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if val == nil {
		return nil
	}

	if obj, ok := val.(map[string]interface{}); ok {
		if kind, ok := obj["kind"].(string); ok && isExpandableListKind(kind) {
			return expandMapList(ctx, obj, kind, listDepth, limits, remainingJSONBytes, emit)
		}
	}

	data, err := marshalBoundedJSON(val, remainingJSONBytes(), limits.MaxJSONBytes)
	if err != nil {
		return err
	}
	return emit(data)
}

func expandMapList(ctx context.Context, obj map[string]interface{}, kind string, listDepth int, limits DecodeLimits, remainingJSONBytes func() int64, emit func([]byte) error) error {
	maxListDepth := limits.effectiveListDepth()
	if listDepth >= maxListDepth {
		return &InputLimitError{
			Reason: fmt.Sprintf("maximum List nesting depth (%d) exceeded", maxListDepth),
		}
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
		if err := ctx.Err(); err != nil {
			return err
		}
		itemObj, ok := item.(map[string]interface{})
		if !ok {
			return fmt.Errorf("invalid %s item: expected object", kind)
		}
		if expectedItemKind != "" {
			if err := applyTypedListDefaults(itemObj, expectedItemKind, apiVersion); err != nil {
				return err
			}
		}
		if err := emitDecodedValue(ctx, itemObj, listDepth+1, limits, remainingJSONBytes, emit); err != nil {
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

type jsonSizeEstimator struct {
	used      int64
	budget    int64
	hardLimit int64
}

func (e *jsonSizeEstimator) add(n int64) error {
	if e == nil || e.budget <= 0 {
		return nil
	}
	e.used += n
	if e.used > e.budget {
		return &InputLimitError{
			Reason: fmt.Sprintf("maximum decoded JSON size (%d bytes) exceeded", e.hardLimit),
		}
	}
	return nil
}

type limitedJSONBuffer struct {
	buf       bytes.Buffer
	limit     int64
	hardLimit int64
}

func (b *limitedJSONBuffer) Write(p []byte) (int, error) {
	if int64(b.buf.Len())+int64(len(p)) > b.limit {
		return 0, &InputLimitError{
			Reason: fmt.Sprintf("maximum decoded JSON size (%d bytes) exceeded", b.hardLimit),
		}
	}
	return b.buf.Write(p)
}

func marshalBoundedJSON(val interface{}, remaining, hardLimit int64) ([]byte, error) {
	if hardLimit <= 0 {
		return json.Marshal(val)
	}
	if remaining < 0 {
		return nil, &InputLimitError{
			Reason: fmt.Sprintf("maximum decoded JSON size (%d bytes) exceeded", hardLimit),
		}
	}
	// json.NewEncoder appends a trailing '\n', so allow 1 extra byte during write.
	lb := &limitedJSONBuffer{
		limit:     remaining + 1,
		hardLimit: hardLimit,
	}
	if err := json.NewEncoder(lb).Encode(val); err != nil {
		return nil, err
	}
	out := bytes.TrimSuffix(lb.buf.Bytes(), []byte("\n"))
	if int64(len(out)) > remaining {
		return nil, &InputLimitError{
			Reason: fmt.Sprintf("maximum decoded JSON size (%d bytes) exceeded", hardLimit),
		}
	}
	return out, nil
}

func toJSONCompatible(ctx context.Context, yamlObj interface{}, depth, maxDepth int, est *jsonSizeEstimator) (interface{}, error) {
	if depth > maxDepth {
		return nil, &InputLimitError{
			Reason: fmt.Sprintf("maximum YAML nesting depth (%d) exceeded", maxDepth),
		}
	}

	switch typed := yamlObj.(type) {
	case map[interface{}]interface{}:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := est.add(2); err != nil {
			return nil, err
		}
		strMap := make(map[string]interface{}, len(typed))
		first := true
		for k, v := range typed {
			keyString, err := yamlKeyToString(k, v)
			if err != nil {
				return nil, err
			}
			if _, exists := strMap[keyString]; exists {
				return nil, fmt.Errorf("duplicate key %q after string conversion", keyString)
			}
			charge := int64(len(keyString)) + 3
			if !first {
				charge++
			}
			first = false
			if err := est.add(charge); err != nil {
				return nil, err
			}
			convertedVal, err := toJSONCompatible(ctx, v, depth+1, maxDepth, est)
			if err != nil {
				return nil, err
			}
			strMap[keyString] = convertedVal
		}
		return strMap, nil
	case map[string]interface{}:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := est.add(2); err != nil {
			return nil, err
		}
		strMap := make(map[string]interface{}, len(typed))
		first := true
		for k, v := range typed {
			charge := int64(len(k)) + 3
			if !first {
				charge++
			}
			first = false
			if err := est.add(charge); err != nil {
				return nil, err
			}
			convertedVal, err := toJSONCompatible(ctx, v, depth+1, maxDepth, est)
			if err != nil {
				return nil, err
			}
			strMap[k] = convertedVal
		}
		return strMap, nil
	case []interface{}:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := est.add(2); err != nil {
			return nil, err
		}
		arr := make([]interface{}, len(typed))
		for i, v := range typed {
			if i > 0 {
				if err := est.add(1); err != nil {
					return nil, err
				}
			}
			convertedVal, err := toJSONCompatible(ctx, v, depth+1, maxDepth, est)
			if err != nil {
				return nil, err
			}
			arr[i] = convertedVal
		}
		return arr, nil
	case string:
		if err := est.add(int64(len(typed)) + 2); err != nil {
			return nil, err
		}
		return typed, nil
	case bool, nil:
		if err := est.add(4); err != nil {
			return nil, err
		}
		return typed, nil
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) {
			return nil, fmt.Errorf("unsupported non-finite float value: %v", typed)
		}
		if err := est.add(1); err != nil {
			return nil, err
		}
		return typed, nil
	default:
		if err := est.add(1); err != nil {
			return nil, err
		}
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
