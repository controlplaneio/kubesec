package ruler

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/thedevsaddam/gojsonq/v2"
	"go.uber.org/zap"
	"sigs.k8s.io/yaml"

	"github.com/controlplaneio/kubesec/v2/pkg/rules"
)

type Ruleset struct {
	Rules  []Rule
	logger *zap.SugaredLogger
}

type InvalidInputError struct {
}

func (e *InvalidInputError) Error() string {
	return "Invalid input"
}

func NewRuleset(logger *zap.SugaredLogger, ruleIDs ...string) (*Ruleset, error) {
	allRules := []Rule{
		{
			Predicate: rules.HostNetwork,
			ID:        "HostNetwork",
			Selector:  ".spec .hostNetwork == true",
			Reason:    "Sharing the host's network namespace permits processes in the pod to communicate with processes bound to the host's loopback adapter",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    -9,
		},
		{
			Predicate: rules.HostPID,
			ID:        "HostPID",
			Selector:  ".spec .hostPID == true",
			Reason:    "Sharing the host's PID namespace allows visibility of processes on the host, potentially leaking information such as environment variables and configuration",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    -9,
		},
		{
			Predicate: rules.HostIPC,
			ID:        "HostIPC",
			Selector:  ".spec .hostIPC == true",
			Reason:    "Sharing the host's IPC namespace allows container processes to communicate with processes on the host",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    -9,
		},
		{
			Predicate: rules.ReadOnlyRootFilesystem,
			ID:        "ReadOnlyRootFilesystem",
			Selector:  "containers[] .securityContext .readOnlyRootFilesystem == true",
			Reason:    "An immutable root filesystem can prevent malicious binaries being added to PATH and increase attack cost",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    1,
			Advise:    3,
		},
		{
			Predicate: rules.RunAsNonRoot,
			ID:        "RunAsNonRoot",
			Selector:  ".spec, .spec.containers[] | .securityContext .runAsNonRoot == true",
			Reason:    "Force the running image to run as a non-root user to ensure least privilege",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    1,
			Advise:    10,
		},
		{
			Predicate: rules.RunAsUser,
			ID:        "RunAsUser",
			Selector:  ".spec, .spec.containers[] | .securityContext .runAsUser -gt 10000",
			Reason:    "Run as a high-UID user to avoid conflicts with the host's users",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    1,
			Advise:    4,
		},
		{
			Predicate: rules.RunAsGroup,
			ID:        "RunAsGroup",
			Selector:  ".spec, .spec.containers[] | .securityContext .runAsGroup -gt 10000",
			Reason:    "Run as a high-UID group to avoid conflicts with the host's groups",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    1,
			Advise:    4,
		},
		{
			Predicate: rules.Privileged,
			ID:        "Privileged",
			Selector:  "containers[] .securityContext .privileged == true",
			Reason:    "Privileged containers can allow almost completely unrestricted host access",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    -30,
		},
		{
			Predicate: rules.CapSysAdmin,
			ID:        "CapSysAdmin",
			Selector:  "containers[] .securityContext .capabilities .add == SYS_ADMIN",
			Reason:    "CAP_SYS_ADMIN is the most privileged capability and should always be avoided",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    -30,
		},
		{
			Predicate: rules.CapDropAny,
			ID:        "CapDropAny",
			Selector:  "containers[] .securityContext .capabilities .drop",
			Reason:    "Reducing kernel capabilities available to a container limits its attack surface",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    1,
		},
		{
			Predicate: rules.CapDropAll,
			ID:        "CapDropAll",
			Selector:  "containers[] .securityContext .capabilities .drop | index(\"ALL\")",
			Reason:    "Drop all capabilities and add only those required to reduce syscall attack surface",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    1,
		},
		{
			Predicate: rules.DockerSock,
			ID:        "DockerSock",
			Selector:  "volumes[] .hostPath .path == /var/run/docker.sock",
			Reason:    "Mounting the docker.socket leaks information about other containers and can allow container breakout",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    -9,
		},
		{
			Predicate: rules.ProcMount,
			ID:        "ProcMount",
			Selector:  "volumes[] .hostPath .path == /proc",
			Reason:    "Mounting the proc directory from the host system into a container gives access to information about other containers running on the same host and can allow container breakout",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    -9,
		},
		{
			Predicate: rules.RequestsCPU,
			ID:        "RequestsCPU",
			Selector:  "containers[] .resources .requests .cpu",
			Reason:    "Enforcing CPU requests aids a fair balancing of resources across the cluster",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    1,
		},
		{
			Predicate: rules.LimitsCPU,
			ID:        "LimitsCPU",
			Selector:  "containers[] .resources .limits .cpu",
			Reason:    "Enforcing CPU limits prevents DOS via resource exhaustion",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    1,
		},
		{
			Predicate: rules.RequestsMemory,
			ID:        "RequestsMemory",
			Selector:  "containers[] .resources .requests .memory",
			Reason:    "Enforcing memory requests aids a fair balancing of resources across the cluster",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    1,
		},
		{
			Predicate: rules.LimitsMemory,
			ID:        "LimitsMemory",
			Selector:  "containers[] .resources .limits .memory",
			Reason:    "Enforcing memory limits prevents DOS via resource exhaustion",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    1,
		},
		{
			Predicate: rules.ServiceAccountName,
			ID:        "ServiceAccountName",
			Selector:  ".spec .serviceAccountName",
			Reason:    "Service accounts restrict Kubernetes API access and should be configured with least privilege",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    3,
		},
		{
			Predicate: rules.HostAliases,
			ID:        "HostAliases",
			Selector:  ".spec .hostAliases",
			Reason:    "Managing /etc/hosts aliases can prevent the container from modifying the file after a pod's containers have already been started. DNS should be managed by the orchestrator",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    -3,
		},
		{
			Predicate: rules.SeccompAny,
			ID:        "SeccompAny",
			Selector:  ".spec .securityContext .seccompProfile .type | .spec .containers[] .securityContext .seccompProfile .type | .spec .initContainers[] .securityContext .seccompProfile .type | .spec .ephemeralContainers[] .securityContext .seccompProfile .type",
			Reason:    "Seccomp profiles set minimum privilege and secure against unknown threats",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    1,
		},
		{
			Predicate: rules.SeccompUnconfined,
			ID:        "SeccompUnconfined",
			Selector:  ".spec .securityContext .seccompProfile .type | .spec .containers[] .securityContext .seccompProfile .type | .spec .initContainers[] .securityContext .seccompProfile .type | .spec .ephemeralContainers[] .securityContext .seccompProfile .type",
			Reason:    "Unconfined Seccomp profiles have full system call access",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    -1,
		},
		{
			Predicate: rules.ApparmorAny,
			ID:        "ApparmorAny",
			Selector:  ".spec .securityContext .appArmorProfile .type | .spec .containers[] .securityContext .appArmorProfile .type | .spec .initContainers[] .securityContext .appArmorProfile .type | .spec .ephemeralContainers[] .securityContext .appArmorProfile .type",
			Reason:    "Well defined AppArmor policies may provide greater protection from unknown threats.",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    3,
		},
		{
			Predicate: rules.ApparmorUnconfined,
			ID:        "ApparmorUnconfined",
			Selector:  ".spec .securityContext .appArmorProfile .type | .spec .containers[] .securityContext .appArmorProfile .type | .spec .initContainers[] .securityContext .appArmorProfile .type | .spec .ephemeralContainers[] .securityContext .appArmorProfile .type",
			Reason:    "Unconfined AppArmor profiles disable AppArmor enforcement on the workloads",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    -1,
		},
		{
			Predicate: rules.VolumeClaimAccessModeReadWriteOnce,
			ID:        "VolumeClaimAccessModeReadWriteOnce",
			Selector:  ".spec .volumeClaimTemplates[] .spec .accessModes | index(\"ReadWriteOnce\")",
			Reason:    "Setting the access mode of ReadWriteOnce on volumeClaimTemplates (if any exist) allows only one node to mount the persistentVolume",
			Kinds:     []string{"StatefulSet"},
			Points:    1,
		},
		{
			Predicate: rules.VolumeClaimRequestsStorage,
			ID:        "VolumeClaimRequestsStorage",
			Selector:  ".spec .volumeClaimTemplates[] .spec .resources .requests .storage",
			Reason:    "Setting a storage request on volumeClaimTemplates (if any exist) allows for the StatefulSet's PVCs to be bound to appropriately sized PVs.",
			Kinds:     []string{"StatefulSet"},
			Points:    1,
		},
		{
			Predicate: rules.AllowPrivilegeEscalation,
			ID:        "AllowPrivilegeEscalation",
			Selector:  "containers[] .securityContext .allowPrivilegeEscalation == true",
			Reason:    "Ensure a non-root process can not gain more privileges",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    -7,
		},
		{
			Predicate: rules.AutomountServiceAccountToken,
			ID:        "AutomountServiceAccountToken",
			Selector:  ".spec .automountServiceAccountToken == false",
			Reason:    "Disabling the automounting of Service Account Token reduces the attack surface of the API server",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    1,
		},
		{
			Predicate: rules.HostUsers,
			ID:        "HostUsers",
			Selector:  ".spec .hostUsers == false",
			Reason:    "A user namespace for a Pod is enabled by setting the hostUsers field of Pod .spec, which can prevent various attacks",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    1,
		},
		{
			Predicate: rules.SecretsAsEnvironmentVariables,
			ID:        "SecretsAsEnvironmentVariables",
			Selector:  ".spec .containers[] .env[] .valueFrom .secretKeyRef | .spec .initContainers[] .env[] .valueFrom .secretKeyRef | .spec .ephemeralContainers[] .env[] .valueFrom .secretKeyRef | .spec .containers[] .envFrom[] .secretRef | .spec .initContainers[] .envFrom[] .secretRef | .spec .ephemeralContainers[] .envFrom[] .secretRef",
			Reason:    "Secrets passed as environment variables can be easily exposed through application logs, crash dumps, and system process inspection",
			Kinds:     []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"},
			Points:    -5,
		},
		{
			Predicate: rules.BindingsToSystemAnonymous,
			ID:        "BindingsToSystemAnonymous",
			Selector:  ".subjects[] .name == \"system:anonymous\"",
			Reason:    "Binding a Role or a ClusterRole to user system:anonymous gives any unauthenticated user the permissions granted by that role",
			Kinds:     []string{"RoleBinding", "ClusterRoleBinding"},
			Points:    -30,
		},
	}

	// If no specific IDs were passed, return all rules.
	if len(ruleIDs) == 0 {
		return &Ruleset{Rules: allRules, logger: logger}, nil
	}

	// Map all available rules for validation and fast lookup
	availableRules := make(map[string]Rule, len(allRules))
	for _, rule := range allRules {
		availableRules[rule.ID] = rule
	}

	var filteredRules []Rule
	var invalidIDs []string

	// Validate requested rules
	for _, id := range ruleIDs {
		if rule, exists := availableRules[id]; exists {
			filteredRules = append(filteredRules, rule)
		} else {
			invalidIDs = append(invalidIDs, id)
		}
	}

	// Fail if any invalid IDs were provided
	if len(invalidIDs) > 0 {
		return nil, fmt.Errorf("invalid rule IDs requested: %s", strings.Join(invalidIDs, ", "))
	}

	return &Ruleset{
		Rules:  filteredRules,
		logger: logger,
	}, nil
}

func (rs *Ruleset) Run(fileName string, fileBytes []byte, schemaConfig SchemaConfig) ([]Report, error) {
	reports := make([]Report, 0)

	isJSON := json.Valid(fileBytes)
	if isJSON {
		report := rs.generateReport(fileName, fileBytes, schemaConfig)
		reports = append(reports, report)
	} else {
		lineBreak := detectLineBreak(fileBytes)
		bits := bytes.Split(fileBytes, []byte(lineBreak+"---"+lineBreak))
		for i, d := range bits {
			doc := bytes.TrimSpace(d)

			// If empty or just a header
			if len(doc) == 0 || (len(doc) == 3 && string(doc) == "---") {
				// if we're at the end and there are no reports
				if len(bits) == i+1 && len(reports) == 0 {
					rs.logger.Debugf("empty and no records, erroring")
					return nil, &InvalidInputError{}
				}
				rs.logger.Debugf("empty but still more docs, continuing")
				continue
			}

			data, err := yaml.YAMLToJSON(doc)
			if err != nil {
				return reports, err
			}
			report := rs.generateReport(fileName, data, schemaConfig)
			reports = append(reports, report)
		}
	}

	return reports, nil
}

type InTotoLink struct {
	Type        string                 `json:"_type,omitempty"`
	Schema      string                 `json:"_schema,omitempty"`
	Name        string                 `json:"name,omitempty"`
	PayloadType string                 `json:"payloadType,omitempty"`
	Materials   map[string]interface{} `json:"materials,omitempty"`
	Products    map[string]interface{} `json:"products,omitempty"`
	ByProducts  map[string]interface{} `json:"byproducts,omitempty"`
	Command     []string               `json:"command,omitempty"`
	Environment map[string]interface{} `json:"environment,omitempty"`
}

type InTotoSignature struct {
	KeyID       string `json:"keyid"`
	Sig         string `json:"sig"`
	Certificate string `json:"certificate,omitempty"`
}

type InTotoMetablock struct {
	Signed     interface{}       `json:"signed"`
	Signatures []InTotoSignature `json:"signatures"`
}

func GenerateInTotoLink(reports []Report, fileBytes []byte) InTotoMetablock {

	var linkMb InTotoMetablock

	materials := make(map[string]interface{})
	request := make(map[string]interface{})

	// INFO: it appears that the last newline of the yaml is removed when
	// receiving, which makes the integrity check fail on other implementations
	fileBytes = append(fileBytes, 10)

	request["sha256"] = fmt.Sprintf("%x", sha256.Sum256([]uint8(fileBytes)))

	// TODO: the filename should be a parameter passed to the report (as it is
	// very likely other filenames will exist in supply chains)
	materials["deployment.yml"] = request

	products := make(map[string]interface{})
	for _, report := range reports {
		reportArtifact := make(map[string]interface{})
		// FIXME: encoding as json now for integrity check, this is the wrong way
		// to compute the hash over the result. Also, some error checking would be
		// more than ideal.
		reportValue, _ := json.Marshal(report)
		reportArtifact["sha256"] =
			fmt.Sprintf("%x", sha256.Sum256([]uint8(reportValue)))
		products[report.Object] = reportArtifact
	}

	linkMb.Signatures = []InTotoSignature{}
	linkMb.Signed = InTotoLink{
		Type:        "link",
		Name:        "kubesec",
		Materials:   materials,
		Products:    products,
		ByProducts:  map[string]interface{}{},
		Command:     []string{},
		Environment: map[string]interface{}{},
	}

	return linkMb
}

func appendUniqueRule(uniqueRules []RuleRef, newRule RuleRef) []RuleRef {
	if !containsRule(uniqueRules[:], newRule) {
		uniqueRules = append(uniqueRules, newRule)
	}
	return uniqueRules
}

func containsRule(rules []RuleRef, newRule RuleRef) bool {
	for _, rule := range rules {
		if reflect.DeepEqual(rule, newRule) {
			return true
		}
	}
	return false
}

func (rs *Ruleset) generateReport(fileName string, json []byte, schemaConfig SchemaConfig) Report {
	report := Report{
		Object:   getObjectName(json),
		FileName: fileName,
		Score:    0,
		Rules:    make([]RuleRef, 0),
		Scoring: RuleScoring{
			Advise:   make([]RuleRef, 0),
			Passed:   make([]RuleRef, 0),
			Critical: make([]RuleRef, 0),
		},
		Valid: true,
	}

	// validate resource with kubeconform
	if !schemaConfig.DisableValidation {
		report = validateSchema(report, json, schemaConfig)
		if report.Message != "" {
			report.Valid = false
			return report
		}
	}

	// check kubesec rules
	return rs.checkRules(report, json)
}

// checkRules checks the resource against the kubesec rules
// and updates the provided Report.
func (rs *Ruleset) checkRules(report Report, json []byte) Report {
	// run rules in parallel
	ch := make(chan RuleRef, len(rs.Rules))
	var wg sync.WaitGroup
	for _, rule := range rs.Rules {
		wg.Add(1)
		go eval(json, rule, ch, &wg)
	}
	wg.Wait()
	close(ch)

	// collect results
	var appliedRules int
	for ruleRef := range ch {
		appliedRules++

		report.Rules = appendUniqueRule(report.Rules, ruleRef)

		if ruleRef.Containers > 0 {
			if ruleRef.Points >= 0 {
				rs.logger.Debugf("positive score rule matched %v (%v points)", ruleRef.Selector, ruleRef.Points)
				report.Score += ruleRef.Points
				report.Scoring.Passed = append(report.Scoring.Passed, ruleRef)
			}

			if ruleRef.Points < 0 {
				rs.logger.Debugf("negative score rule matched %v (%v points)", ruleRef.Selector, ruleRef.Points)
				report.Score += ruleRef.Points
				report.Scoring.Critical = append(report.Scoring.Critical, ruleRef)
			}
		} else if ruleRef.Points >= 0 {
			rs.logger.Debugf("positive score rule failed %v (%v points)", ruleRef.Selector, ruleRef.Points)
			report.Scoring.Advise = append(report.Scoring.Advise, ruleRef)
		}
	}

	if appliedRules < 1 {
		report.Message = "This resource kind is not supported by kubesec"
	} else if report.Score >= 0 {
		report.Message = fmt.Sprintf("Passed with a score of %v points", report.Score)
	} else {
		report.Message = fmt.Sprintf("Failed with a score of %v points", report.Score)
	}

	// sort results into priority order
	sort.Sort(RuleRefCustomOrder(report.Scoring.Critical))
	sort.Sort(RuleRefCustomOrder(report.Scoring.Passed))
	sort.Sort(RuleRefCustomOrder(report.Scoring.Advise))

	return report
}

func eval(json []byte, rule Rule, ch chan RuleRef, wg *sync.WaitGroup) {
	defer wg.Done()

	containers, err := rule.Eval(json)

	// skip rule if it doesn't apply to object kind
	switch err.(type) {
	case *NotSupportedError:
		return
	}

	result := RuleRef{
		Containers: containers,
		ID:         rule.ID,
		Points:     rule.Points,
		Reason:     rule.Reason,
		Selector:   rule.Selector,
		Link:       rule.Link,
	}

	ch <- result
}

// getObjectName returns <kind>/<name>.<namespace>
func getObjectName(json []byte) string {
	jq := gojsonq.New().Reader(bytes.NewReader(json))
	if len(jq.Errors()) > 0 {
		return "Unknown"
	}

	kind := jq.Copy().From("kind").Get()
	if kind == nil {
		return "Unknown"
	}
	object := fmt.Sprintf("%v", kind)

	name := jq.Copy().From("metadata.name").Get()
	if name == nil {
		object += "/undefined"
	} else {
		object += fmt.Sprintf("/%v", name)
	}

	namespace := jq.Copy().From("metadata.namespace").Get()
	if namespace == nil {
		object += ".default"
	} else {
		object += fmt.Sprintf(".%v", namespace)
	}

	return object
}

func detectLineBreak(haystack []byte) string {
	windowsLineEnding := bytes.Contains(haystack, []byte("\r\n"))
	if windowsLineEnding && runtime.GOOS == "windows" {
		return "\r\n"
	}
	return "\n"
}
