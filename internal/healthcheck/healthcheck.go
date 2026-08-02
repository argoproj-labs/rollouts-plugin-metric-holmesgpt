// Package healthcheck builds and reads unstructured representations of the
// HolmesGPT HealthCheck CRD (holmesgpt.dev/v1alpha1, see
// holmesgpt/helm/holmes/crds/healthcheck.yaml and
// holmesgpt/holmes_operator/models.py). There is no generated Go client for
// this CRD since the operator is implemented in Python (kopf), so the plugin
// talks to it via client-go's dynamic client and unstructured.Unstructured.
package healthcheck

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersionResource identifies the HolmesGPT HealthCheck CRD.
var GroupVersionResource = schema.GroupVersionResource{
	Group:    "holmesgpt.dev",
	Version:  "v1alpha1",
	Resource: "healthchecks",
}

const Kind = "HealthCheck"

// Phase mirrors holmes_operator/models.py CheckPhase.
type Phase string

const (
	PhasePending   Phase = "Pending"
	PhaseRunning   Phase = "Running"
	PhaseCompleted Phase = "Completed"
	PhaseFailed    Phase = "Failed"
)

// Result mirrors holmes_operator/models.py CheckStatus.
type Result string

const (
	ResultPass  Result = "pass"
	ResultFail  Result = "fail"
	ResultError Result = "error"
)

const (
	DefaultTimeoutSeconds      = 300
	DefaultMode                = "monitor"
	DefaultPollIntervalSeconds = 5
)

// Destination is a HealthCheck alert destination (spec.destinations[]),
// only used when Config.Mode == "alert".
type Destination struct {
	Type   string                 `json:"type"`
	Config map[string]interface{} `json:"config,omitempty"`
}

// Config is the plugin's user-facing configuration, parsed from
// metric.Provider.Plugin["argoproj-labs/rollouts-plugin-metric-holmesgpt"].
type Config struct {
	// Query is the natural language health question passed to HealthCheck spec.query. Required.
	Query string `json:"query"`
	// Namespace to create the HealthCheck in. Defaults to the AnalysisRun's namespace.
	Namespace string `json:"namespace,omitempty"`
	// Timeout is HealthCheck spec.timeout in seconds. Defaults to DefaultTimeoutSeconds.
	Timeout int `json:"timeout,omitempty"`
	// Mode is HealthCheck spec.mode ("alert" or "monitor"). Defaults to DefaultMode.
	Mode string `json:"mode,omitempty"`
	// Model overrides the LLM model used for this check (HealthCheck spec.model).
	Model string `json:"model,omitempty"`
	// Destinations are alert destinations, only used when Mode == "alert".
	Destinations []Destination `json:"destinations,omitempty"`
	// PollIntervalSeconds controls how often Resume() re-checks the HealthCheck status.
	// Defaults to DefaultPollIntervalSeconds.
	PollIntervalSeconds int `json:"pollIntervalSeconds,omitempty"`
}

// Build returns an unstructured HealthCheck object ready to be created via
// the dynamic client.
func Build(name, namespace string, labels, annotations map[string]string, ownerRefs []metav1.OwnerReference, cfg Config) *unstructured.Unstructured {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeoutSeconds
	}
	mode := cfg.Mode
	if mode == "" {
		mode = DefaultMode
	}

	spec := map[string]interface{}{
		"query":   cfg.Query,
		"timeout": int64(timeout),
		"mode":    mode,
	}
	if cfg.Model != "" {
		spec["model"] = cfg.Model
	}
	if len(cfg.Destinations) > 0 {
		dests := make([]interface{}, 0, len(cfg.Destinations))
		for _, d := range cfg.Destinations {
			dest := map[string]interface{}{"type": d.Type}
			if len(d.Config) > 0 {
				dest["config"] = d.Config
			}
			dests = append(dests, dest)
		}
		spec["destinations"] = dests
	}

	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": GroupVersionResource.GroupVersion().String(),
			"kind":       Kind,
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": namespace,
			},
			"spec": spec,
		},
	}
	if len(labels) > 0 {
		obj.SetLabels(labels)
	}
	if len(annotations) > 0 {
		obj.SetAnnotations(annotations)
	}
	if len(ownerRefs) > 0 {
		obj.SetOwnerReferences(ownerRefs)
	}
	return obj
}

// Status is the subset of HealthCheck .status fields the plugin reads.
type Status struct {
	Phase     Phase
	Result    Result
	Message   string
	Rationale string
	Error     string
	ModelUsed string
}

// ReadStatus extracts Status from an unstructured HealthCheck object. Fields
// the operator hasn't written yet (e.g. still Pending) come back as zero
// values, which callers treat as "not yet terminal".
func ReadStatus(obj *unstructured.Unstructured) Status {
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	result, _, _ := unstructured.NestedString(obj.Object, "status", "result")
	message, _, _ := unstructured.NestedString(obj.Object, "status", "message")
	rationale, _, _ := unstructured.NestedString(obj.Object, "status", "rationale")
	errStr, _, _ := unstructured.NestedString(obj.Object, "status", "error")
	modelUsed, _, _ := unstructured.NestedString(obj.Object, "status", "modelUsed")
	return Status{
		Phase:     Phase(phase),
		Result:    Result(result),
		Message:   message,
		Rationale: rationale,
		Error:     errStr,
		ModelUsed: modelUsed,
	}
}
