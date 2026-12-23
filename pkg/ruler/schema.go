package ruler

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/yannh/kubeconform/pkg/resource"
	"github.com/yannh/kubeconform/pkg/validator"
)

const maxCachedSchemaKeys = 1024

// SchemaConfig hold the configuration of the schema validaton.
type SchemaConfig struct {
	// DisableValidation disables the validation of the manifests against
	// Kubernetes JSON schema. Set to true when the source manifests
	// comes directly from the cluster (e.g: webhook, kubectl plugin).
	DisableValidation bool

	// Locations defines the locations of the schemas. This follows the
	// same logic as the -schema-location flag from kubeconform.
	Locations []string

	// ValidatorOpts are the options from kubeconform validator.
	ValidatorOpts validator.Opts
}

func NewDefaultSchemaConfig() SchemaConfig {
	return SchemaConfig{
		ValidatorOpts: validator.Opts{
			Strict: true,
		},
	}
}

type resourceValidator interface {
	ValidateResource(res resource.Resource) validator.Result
}

func newResourceValidator(schemaConfig SchemaConfig) (resourceValidator, error) {
	if schemaConfig.DisableValidation {
		return nil, nil
	}
	return validator.New(schemaConfig.Locations, schemaConfig.ValidatorOpts)
}

// SchemaValidator wraps a lazily initialized, concurrency-safe kubeconform
// validator that can be reused across scans and HTTP requests. To prevent
// unbounded growth in kubeconform's in-memory schema cache when exposed to
// arbitrary unknown resource kinds, the underlying validator rotates once the
// number of distinct (apiVersion, kind) keys reaches maxKeys.
type SchemaValidator struct {
	cfg     SchemaConfig
	maxKeys int

	mu      sync.Mutex
	val     resourceValidator
	initErr error
	inited  bool
	seen    map[string]struct{}
}

// NewSchemaValidator constructs a reusable SchemaValidator for cfg.
func NewSchemaValidator(cfg SchemaConfig) *SchemaValidator {
	return &SchemaValidator{
		cfg:     cfg,
		maxKeys: maxCachedSchemaKeys,
	}
}

func (sv *SchemaValidator) acquire(jsonBytes []byte) (resourceValidator, error) {
	if sv == nil || sv.cfg.DisableValidation {
		return nil, nil
	}

	gvkKey := extractGVKKey(jsonBytes)

	sv.mu.Lock()
	defer sv.mu.Unlock()

	if !sv.inited {
		sv.val, sv.initErr = newResourceValidator(sv.cfg)
		sv.inited = true
		sv.seen = make(map[string]struct{})
	}
	if sv.initErr != nil {
		return nil, sv.initErr
	}

	if gvkKey != "" {
		if _, ok := sv.seen[gvkKey]; !ok {
			limit := sv.maxKeys
			if limit <= 0 {
				limit = maxCachedSchemaKeys
			}
			if len(sv.seen) >= limit {
				if rotated, err := newResourceValidator(sv.cfg); err == nil {
					sv.val = rotated
					sv.seen = make(map[string]struct{})
				}
			}
			sv.seen[gvkKey] = struct{}{}
		}
	}

	return sv.val, nil
}

func (sv *SchemaValidator) validate(ctx context.Context, report Report, jsonBytes []byte) (Report, error) {
	if err := ctx.Err(); err != nil {
		return report, err
	}
	v, initErr := sv.acquire(jsonBytes)
	return validateSchema(ctx, report, jsonBytes, v, initErr)
}

func extractGVKKey(jsonBytes []byte) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(jsonBytes, &fields); err != nil {
		return ""
	}
	var kind, apiVersion string
	if rawKind, ok := fields["kind"]; ok {
		_ = json.Unmarshal(rawKind, &kind)
	}
	if rawVer, ok := fields["apiVersion"]; ok {
		_ = json.Unmarshal(rawVer, &apiVersion)
	}
	if kind == "" && apiVersion == "" {
		return ""
	}
	return apiVersion + "\x00" + kind
}

// validateSchema validates a single resource directly using kubeconform's
// ValidateResource API (avoiding per-document validator construction and
// FromStream's 4 MiB scanner buffer allocation).
//
// It selects on ctx.Done() so callers observe scan deadlines and client
// cancellations promptly even if a remote schema endpoint stalls. Because
// kubeconform v0.8.0's internal HTTP loader does not accept a context.Context,
// an in-flight remote schema GET still finishes in the background; production
// HTTP deployments should supply local schemas via --schema-location /
// SCHEMA_LOCATION.
func validateSchema(ctx context.Context, report Report, jsonBytes []byte, v resourceValidator, initErr error) (Report, error) {
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if initErr != nil {
		report.Message += fmt.Sprintf("failed initializing validator: %s", initErr)
		return report, nil
	}
	if v == nil {
		return report, nil
	}

	resCh := make(chan validator.Result, 1)
	go func() {
		resCh <- v.ValidateResource(resource.Resource{
			Path:  report.FileName,
			Bytes: jsonBytes,
		})
	}()

	var res validator.Result
	select {
	case <-ctx.Done():
		return report, ctx.Err()
	case res = <-resCh:
	}

	if res.Status == validator.Invalid && res.Err != nil {
		report.Message += res.Err.Error() + "\n"
	}
	if res.Status == validator.Error && res.Err != nil {
		report.Message += res.Err.Error()
	}

	return report, nil
}
