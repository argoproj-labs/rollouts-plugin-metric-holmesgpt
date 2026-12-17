// Package plugin implements an Argo Rollouts metric provider plugin
// (https://argo-rollouts.readthedocs.io/en/stable/analysis/plugins/) that
// gates analysis on a HolmesGPT HealthCheck (holmesgpt.dev/v1alpha1). It
// creates a HealthCheck custom resource per measurement and polls its
// status, mirroring the shape of argo-rollouts' built-in Job provider
// (metricproviders/job/job.go) but targeting the HealthCheck CRD instead of
// a batchv1.Job.
package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/argoproj/argo-rollouts/metricproviders/plugin/rpc"
	"github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	analysisutil "github.com/argoproj/argo-rollouts/utils/analysis"
	"github.com/argoproj/argo-rollouts/utils/defaults"
	metricutil "github.com/argoproj/argo-rollouts/utils/metric"
	pluginTypes "github.com/argoproj/argo-rollouts/utils/plugin/types"
	timeutil "github.com/argoproj/argo-rollouts/utils/time"

	"github.com/argoproj-labs/rollouts-plugin-metric-holmesgpt/internal/healthcheck"
)

// ProviderType is both this plugin's Type() and the key under which its
// config is looked up in metric.Provider.Plugin. It must match the "name"
// used to register the plugin in the argo-rollouts-config configmap.
const ProviderType = "argoproj-labs/rollouts-plugin-metric-holmesgpt"

const (
	// AnalysisRunUIDLabelKey labels each HealthCheck with the owning AnalysisRun's UID,
	// used to find/garbage-collect HealthChecks for a given run.
	AnalysisRunUIDLabelKey = "analysisrun.argoproj.io/uid"
	// AnalysisRunNameAnnotationKey records the owning AnalysisRun's name.
	AnalysisRunNameAnnotationKey = "analysisrun.argoproj.io/name"
	// AnalysisRunNamespaceAnnotationKey records the owning AnalysisRun's namespace.
	AnalysisRunNamespaceAnnotationKey = "analysisrun.argoproj.io/namespace"
	// AnalysisRunMetricAnnotationKey records the owning AnalysisRun metric's name.
	AnalysisRunMetricAnnotationKey = "analysisrun.argoproj.io/metric-name"

	// HealthCheckNameKey is the measurement metadata key holding the HealthCheck name.
	HealthCheckNameKey = "healthcheck-name"
	// HealthCheckNamespaceKey is the measurement metadata key holding the HealthCheck namespace.
	HealthCheckNamespaceKey = "healthcheck-namespace"
)

var analysisRunGVK = v1alpha1.SchemeGroupVersion.WithKind("AnalysisRun")
var rolloutGVK = v1alpha1.SchemeGroupVersion.WithKind("Rollout")

// incompleteVerdictRe matches rationale text that reads like a mid-investigation
// status update rather than a completed analysis (e.g. a stale "preliminary"
// message that never got overwritten with the model's final reasoning).
// Deliberately narrow: broader phrases like "will check"/"still investigating"
// are plausible things to say about an unreachable data source *within* a
// completed, genuine FAIL rationale (the AnalysisTemplate's query explicitly
// asks the model to call out unreachable sources), and would cause a false
// downgrade of a real failure. Only match phrasing that's essentially never
// used except as a truncated, in-progress status line.
var incompleteVerdictRe = regexp.MustCompile(`(?i)now checking|preliminary:`)

var _ rpc.MetricProviderPlugin = &RpcPlugin{}

// RpcPlugin is the server-side implementation of the metric provider plugin.
type RpcPlugin struct {
	LogCtx        log.Entry
	dynamicClient dynamic.Interface
}

// InitPlugin builds a Kubernetes dynamic client. It uses the deferred
// kubeconfig loader (falls back to in-cluster config automatically), same
// as argo-rollouts' own trafficrouter-plugin-sample.
func (p *RpcPlugin) InitPlugin() pluginTypes.RpcError {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	configOverrides := &clientcmd.ConfigOverrides{}
	kubeConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, configOverrides)
	restConfig, err := kubeConfig.ClientConfig()
	if err != nil {
		return pluginTypes.RpcError{ErrorString: fmt.Sprintf("failed to load kubeconfig: %s", err)}
	}
	dynamicClient, err := dynamic.NewForConfig(restConfig)
	if err != nil {
		return pluginTypes.RpcError{ErrorString: fmt.Sprintf("failed to create dynamic client: %s", err)}
	}
	p.dynamicClient = dynamicClient
	return pluginTypes.RpcError{}
}

// Type returns the provider type, used to match this plugin against
// metric.Provider.Plugin entries.
func (p *RpcPlugin) Type() string {
	return ProviderType
}

// GetMetadata returns additional metadata displayed as part of the metric result.
func (p *RpcPlugin) GetMetadata(metric v1alpha1.Metric) map[string]string {
	cfg, err := parseConfig(metric)
	if err != nil {
		return nil
	}
	return map[string]string{"ResolvedQuery": cfg.Query}
}

// Run creates a HealthCheck custom resource for this measurement and
// returns immediately with an in-progress measurement; the actual pass/fail
// result is collected by Resume as the operator reconciles the HealthCheck.
func (p *RpcPlugin) Run(run *v1alpha1.AnalysisRun, metric v1alpha1.Metric) v1alpha1.Measurement {
	ctx := context.Background()
	now := timeutil.MetaNow()
	measurement := v1alpha1.Measurement{StartedAt: &now}

	cfg, err := parseConfig(metric)
	if err != nil {
		return metricutil.MarkMeasurementError(measurement, err)
	}
	cfg.Query = rolloutAnalysisContext(run, metric) + cfg.Query

	namespace := healthCheckNamespace(run, cfg)
	name := newHealthCheckName(run, metric)

	objLabels := map[string]string{AnalysisRunUIDLabelKey: string(run.UID)}
	annotations := map[string]string{
		AnalysisRunNameAnnotationKey:      run.Name,
		AnalysisRunNamespaceAnnotationKey: run.Namespace,
		AnalysisRunMetricAnnotationKey:    metric.Name,
	}

	// Owner references can't cross namespaces; skip when the HealthCheck is
	// created in a different namespace than the AnalysisRun (same caveat as
	// the built-in Job provider).
	var ownerRefs []metav1.OwnerReference
	if namespace == run.Namespace {
		ownerRefs = []metav1.OwnerReference{*metav1.NewControllerRef(run, analysisRunGVK)}
	}

	obj := healthcheck.Build(name, namespace, objLabels, annotations, ownerRefs, cfg)

	resourceClient := p.dynamicClient.Resource(healthcheck.GroupVersionResource).Namespace(namespace)
	created, createErr := resourceClient.Create(ctx, obj, metav1.CreateOptions{})
	if createErr != nil {
		if !k8serrors.IsAlreadyExists(createErr) {
			p.LogCtx.Errorf("healthcheck create %s/%s failed: %v", namespace, name, createErr)
			return metricutil.MarkMeasurementError(measurement, createErr)
		}
		existing, getErr := resourceClient.Get(ctx, name, metav1.GetOptions{})
		if getErr != nil {
			p.LogCtx.Errorf("healthcheck create (verify) %s/%s failed: %v", namespace, name, createErr)
			return metricutil.MarkMeasurementError(measurement, createErr)
		}
		if existing.GetLabels()[AnalysisRunUIDLabelKey] != string(run.UID) {
			return metricutil.MarkMeasurementError(measurement, fmt.Errorf("healthcheck %s/%s already exists and is owned by a different AnalysisRun", namespace, name))
		}
		p.LogCtx.Infof("duplicate healthcheck create detected %s/%s", namespace, name)
		created = existing
	}

	measurement.Phase = v1alpha1.AnalysisPhaseRunning
	measurement.Metadata = map[string]string{
		HealthCheckNameKey:      created.GetName(),
		HealthCheckNamespaceKey: created.GetNamespace(),
	}
	// activates Resume immediately to catch fast checks
	measurement.ResumeAt = &now
	p.LogCtx.Infof("healthcheck %s/%s created", created.GetNamespace(), created.GetName())
	return measurement
}

// Resume polls the HealthCheck's status and maps it onto the measurement's
// AnalysisPhase. It keeps re-scheduling itself (via ResumeAt) until the
// HealthCheck completes, fails, or exceeds its configured timeout.
func (p *RpcPlugin) Resume(run *v1alpha1.AnalysisRun, metric v1alpha1.Metric, measurement v1alpha1.Measurement) v1alpha1.Measurement {
	name, namespace, err := getHealthCheckNamespacedName(measurement, run.Namespace)
	if err != nil {
		return metricutil.MarkMeasurementError(measurement, err)
	}

	// Best-effort: config is only needed here for timeout/poll-interval
	// tuning, both of which have sane defaults, so a parse failure isn't fatal.
	cfg, _ := parseConfig(metric)

	obj, err := p.dynamicClient.Resource(healthcheck.GroupVersionResource).Namespace(namespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return metricutil.MarkMeasurementError(measurement, err)
	}

	status := healthcheck.ReadStatus(obj)
	now := timeutil.MetaNow()
	measurement.Value = string(status.Result)
	measurement.Message = firstNonEmpty(status.Error, status.Message, status.Rationale)

	switch status.Phase {
	case healthcheck.PhaseCompleted:
		measurement.FinishedAt = &now
		switch status.Result {
		case healthcheck.ResultPass:
			measurement.Phase = v1alpha1.AnalysisPhaseSuccessful
		case healthcheck.ResultFail:
			if incompleteVerdictRe.MatchString(status.Rationale) {
				// The rationale reads like a mid-investigation status update
				// (e.g. "preliminary... now checking logs and metrics"), not a
				// completed analysis. Trusting this as a real FAIL risks
				// triggering a rollback off a truncated/hallucinated verdict.
				// Use Inconclusive rather than Error: Error counts toward
				// consecutiveErrorLimit (default 4) and can still auto-abort the
				// rollout on repeated occurrences, bypassing the count/failureLimit
				// quorum entirely. Inconclusive instead pauses the rollout for a
				// human to look, which is what an ambiguous verdict warrants.
				measurement.Phase = v1alpha1.AnalysisPhaseInconclusive
				measurement.Message = "HealthCheck returned an incomplete-looking verdict, treating as inconclusive: " + status.Rationale
			} else {
				measurement.Phase = v1alpha1.AnalysisPhaseFailed
			}
		default:
			measurement.Phase = v1alpha1.AnalysisPhaseError
		}
	case healthcheck.PhaseFailed:
		measurement.FinishedAt = &now
		measurement.Phase = v1alpha1.AnalysisPhaseError
	}

	if measurement.Phase.Completed() {
		p.LogCtx.Infof("healthcheck %s/%s completed: %s (result=%s)", namespace, name, measurement.Phase, status.Result)
		return measurement
	}

	// Safety valve: don't let a stuck operator/HealthCheck hang the rollout
	// forever if it never reaches a terminal phase.
	timeoutSeconds := cfg.Timeout
	if timeoutSeconds <= 0 {
		timeoutSeconds = healthcheck.DefaultTimeoutSeconds
	}
	if measurement.StartedAt != nil {
		deadline := measurement.StartedAt.Time.Add(time.Duration(timeoutSeconds)*time.Second + 30*time.Second)
		if now.Time.After(deadline) {
			measurement.FinishedAt = &now
			measurement.Phase = v1alpha1.AnalysisPhaseError
			measurement.Message = fmt.Sprintf("healthcheck %s/%s did not complete within %ds (+30s buffer)", namespace, name, timeoutSeconds)
			p.LogCtx.Warn(measurement.Message)
			return measurement
		}
	}

	measurement.Phase = v1alpha1.AnalysisPhaseRunning
	pollInterval := cfg.PollIntervalSeconds
	if pollInterval <= 0 {
		pollInterval = healthcheck.DefaultPollIntervalSeconds
	}
	resumeTime := metav1.Time{Time: now.Add(time.Duration(pollInterval) * time.Second)}
	measurement.ResumeAt = &resumeTime
	p.LogCtx.Infof("healthcheck %s/%s still %s, resuming in %ds", namespace, name, status.Phase, pollInterval)
	return measurement
}

// Terminate best-effort deletes the HealthCheck. Deleting it can't cancel an
// in-flight LLM call inside the operator, but it stops the CR from lingering
// and matches the built-in Job provider's Terminate behavior.
func (p *RpcPlugin) Terminate(run *v1alpha1.AnalysisRun, metric v1alpha1.Metric, measurement v1alpha1.Measurement) v1alpha1.Measurement {
	name, namespace, err := getHealthCheckNamespacedName(measurement, run.Namespace)
	if err != nil {
		return metricutil.MarkMeasurementError(measurement, err)
	}
	if err := p.deleteHealthCheck(namespace, name); err != nil {
		return metricutil.MarkMeasurementError(measurement, err)
	}
	now := timeutil.MetaNow()
	measurement.FinishedAt = &now
	measurement.Phase = v1alpha1.AnalysisPhaseInconclusive
	p.LogCtx.Infof("healthcheck %s/%s terminated", namespace, name)
	return measurement
}

// GarbageCollect deletes the oldest HealthChecks of this AnalysisRun metric beyond the given limit.
// It only looks in the namespace Run created them in, so a namespaced Role is enough.
func (p *RpcPlugin) GarbageCollect(run *v1alpha1.AnalysisRun, metric v1alpha1.Metric, limit int) pluginTypes.RpcError {
	cfg, err := parseConfig(metric)
	if err != nil {
		return pluginTypes.RpcError{ErrorString: err.Error()}
	}
	namespace := healthCheckNamespace(run, cfg)

	selector := labels.SelectorFromSet(labels.Set{AnalysisRunUIDLabelKey: string(run.UID)}).String()
	list, err := p.dynamicClient.Resource(healthcheck.GroupVersionResource).Namespace(namespace).
		List(context.Background(), metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return pluginTypes.RpcError{ErrorString: err.Error()}
	}

	// The controller collects one metric at a time, each with its own limit.
	var items []unstructured.Unstructured
	for _, item := range list.Items {
		if item.GetAnnotations()[AnalysisRunMetricAnnotationKey] == metric.Name {
			items = append(items, item)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].GetCreationTimestamp().Time.Before(items[j].GetCreationTimestamp().Time)
	})

	total := len(items)
	if total > limit {
		for i := 0; i < total-limit; i++ {
			if err := p.deleteHealthCheck(items[i].GetNamespace(), items[i].GetName()); err != nil {
				return pluginTypes.RpcError{ErrorString: err.Error()}
			}
			p.LogCtx.Infof("healthcheck %s/%s garbage collected", items[i].GetNamespace(), items[i].GetName())
		}
	}
	return pluginTypes.RpcError{}
}

func (p *RpcPlugin) deleteHealthCheck(namespace, name string) error {
	err := p.dynamicClient.Resource(healthcheck.GroupVersionResource).Namespace(namespace).
		Delete(context.Background(), name, metav1.DeleteOptions{})
	if err != nil && !k8serrors.IsNotFound(err) {
		return err
	}
	return nil
}

// healthCheckNamespace returns the namespace HealthChecks are created in for this config.
func healthCheckNamespace(run *v1alpha1.AnalysisRun, cfg healthcheck.Config) string {
	if cfg.Namespace != "" {
		return cfg.Namespace
	}
	return run.Namespace
}

func parseConfig(metric v1alpha1.Metric) (healthcheck.Config, error) {
	cfg := healthcheck.Config{}
	raw, ok := metric.Provider.Plugin[ProviderType]
	if !ok {
		return cfg, fmt.Errorf("no configuration found for plugin %q on metric %q", ProviderType, metric.Name)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("failed to unmarshal %s config: %w", ProviderType, err)
	}
	if cfg.Query == "" {
		return cfg, errors.New("query is required")
	}
	return cfg, nil
}

// rolloutAnalysisContext returns a natural-language preamble describing which
// Rollout and analysis phase this HealthCheck is running for, so the query
// doesn't have to spell it out (and can't get it wrong or stale). It's built
// entirely from the AnalysisRun's own owner reference and labels -- the same
// ones the argo-rollouts controller always sets when it creates an
// AnalysisRun for a Rollout (see argo-rollouts' rollout/analysis.go
// newAnalysisRunFromRollout and utils/analysis/factory.go
// BackgroundLabels/StepLabels) -- so no AnalysisTemplate args are required.
func rolloutAnalysisContext(run *v1alpha1.AnalysisRun, metric v1alpha1.Metric) string {
	rolloutName := run.Name
	if owner := metav1.GetControllerOf(run); owner != nil && owner.Kind == rolloutGVK.Kind {
		rolloutName = owner.Name
	}

	phase := "an analysis run"
	switch run.Labels[v1alpha1.RolloutTypeLabel] {
	case v1alpha1.RolloutTypeStepLabel:
		phase = "a canary analysis step"
		if idx := run.Labels[v1alpha1.RolloutCanaryStepIndexLabel]; idx != "" {
			phase = fmt.Sprintf("canary analysis step #%s", idx)
		}
	case v1alpha1.RolloutTypeBackgroundRunLabel:
		phase = "a background analysis running continuously alongside the rollout"
	case v1alpha1.RolloutTypePrePromotionLabel:
		phase = "a pre-promotion analysis, before traffic is cut over to the new version"
	case v1alpha1.RolloutTypePostPromotionLabel:
		phase = "a post-promotion analysis, after traffic has been cut over to the new version"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "You are running as an automated Argo Rollouts analysis check (%s).\n", phase)
	dryRun := isDryRunMetric(run, metric.Name)
	if dryRun {
		b.WriteString("This is a dry-run check: your verdict is recorded but does NOT gate the rollout.\n")
	} else {
		b.WriteString("Your pass/fail verdict gates this rollout: a fail may trigger an automatic rollback.\n")
	}
	b.WriteString("\n")

	fmt.Fprintf(&b, "Rollout: %s (namespace: %s)", rolloutName, run.Namespace)
	if rev := run.Annotations[revisionAnnotationKey]; rev != "" {
		fmt.Fprintf(&b, ", revision %s", rev)
	}
	b.WriteString(".\n")

	if !run.CreationTimestamp.IsZero() {
		fmt.Fprintf(&b, "Analysis started at %s; focus your investigation on logs, events, and metrics since then.\n",
			run.CreationTimestamp.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "This is check attempt %d.\n", healthCheckIDSuffix(run, metric.Name))

	// Exact kubectl label selectors for the new (canary) vs old (stable) pods,
	// so the check can find them deterministically instead of guessing. The app
	// selector comes from the Rollout's spec.selector.matchLabels, which the
	// controller copies onto the AnalysisRun's labels.
	sel := appPodSelector(run)
	if hash := run.Labels[v1alpha1.DefaultRolloutUniqueLabelKey]; hash != "" {
		hashKey := v1alpha1.DefaultRolloutUniqueLabelKey
		b.WriteString("\nPod label selectors (use with `kubectl get pods -l`):\n")
		fmt.Fprintf(&b, "- New/canary pods: %s\n", joinSelector(sel, fmt.Sprintf("%s=%s", hashKey, hash)))
		fmt.Fprintf(&b, "- Old/stable pods: %s\n", joinSelector(sel, fmt.Sprintf("%s!=%s", hashKey, hash)))
	} else if sel != "" {
		fmt.Fprintf(&b, "\nApp pod label selector (use with `kubectl get pods -l`): %s\n", sel)
	}

	fmt.Fprintf(&b, "\nAnalysisRun: %s\n\n", run.Name)

	// Generic verdict calibration -- applies to every check, so it lives here
	// rather than being copy-pasted into each AnalysisTemplate's query.
	b.WriteString("Use the rollout details and pod selectors above directly; do not spend tool calls re-discovering them. ")
	if !dryRun {
		b.WriteString("Judge whether the new version is materially worse than the stable version and fail only then -- a pod still warming up or a single one-off restart is not a failure. ")
	}
	b.WriteString("End with a clear verdict (healthy or degraded) and the evidence behind it.\n\n")

	return b.String()
}

// revisionAnnotationKey is argo-rollouts' revision annotation
// (utils/annotations.RevisionAnnotation). Hardcoded to avoid importing that
// package for a single stable, public constant.
const revisionAnnotationKey = "rollout.argoproj.io/revision"

// rolloutInternalLabelKeys are the labels the argo-rollouts controller stamps
// onto every AnalysisRun it creates. Everything else on run.Labels is copied
// from the Rollout's spec.selector.matchLabels (the app's pod selector).
var rolloutInternalLabelKeys = map[string]bool{
	v1alpha1.DefaultRolloutUniqueLabelKey: true, // rollouts-pod-template-hash
	v1alpha1.RolloutTypeLabel:             true, // rollout-type
	v1alpha1.RolloutCanaryStepIndexLabel:  true, // step-index
	v1alpha1.LabelKeyControllerInstanceID: true, // argo-rollouts.argoproj.io/controller-instance-id
}

// appPodSelector returns the app's pod label selector in `k=v,k=v` form
// (sorted for deterministic output), built from the AnalysisRun labels minus
// the rollouts-internal bookkeeping labels.
func appPodSelector(run *v1alpha1.AnalysisRun) string {
	keys := make([]string, 0, len(run.Labels))
	for k := range run.Labels {
		if !rolloutInternalLabelKeys[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%s", k, run.Labels[k]))
	}
	return strings.Join(parts, ",")
}

// joinSelector appends a clause to a base selector, handling an empty base.
func joinSelector(base, clause string) string {
	if base == "" {
		return clause
	}
	return base + "," + clause
}

// isDryRunMetric reports whether this metric is configured as dry-run on the
// AnalysisRun (so its result does not gate the rollout). Mirrors argo-rollouts'
// regex matching of spec.dryRun[].metricName against the metric name
// (utils/analysis/helpers.go GetDryRunMetrics).
func isDryRunMetric(run *v1alpha1.AnalysisRun, metricName string) bool {
	for _, dr := range run.Spec.DryRun {
		if matched, _ := regexp.MatchString(dr.MetricName, metricName); matched {
			return true
		}
	}
	return false
}

func getHealthCheckNamespacedName(measurement v1alpha1.Measurement, defaultNamespace string) (name, namespace string, err error) {
	if measurement.Metadata == nil || measurement.Metadata[HealthCheckNameKey] == "" {
		return "", "", errors.New("healthcheck metadata reference missing")
	}
	name = measurement.Metadata[HealthCheckNameKey]
	namespace = measurement.Metadata[HealthCheckNamespaceKey]
	if namespace == "" {
		namespace = defaultNamespace
	}
	return name, namespace, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// newHealthCheckName returns a deterministic name for the HealthCheck
// backing a measurement, truncated to fit Kubernetes' DNS subdomain length
// limit. Mirrors argo-rollouts' Job provider naming scheme
// (metricproviders/job/job.go: newJobName/getJobIDSuffix).
func newHealthCheckName(run *v1alpha1.AnalysisRun, metric v1alpha1.Metric) string {
	id := healthCheckIDSuffix(run, metric.Name)
	name := fmt.Sprintf("%s.%s.%d", run.UID, metric.Name, id)
	if len(name) <= defaults.Kubernetes_DNS_Limit {
		return name
	}
	over := len(name) - defaults.Kubernetes_DNS_Limit
	truncateTo := len(metric.Name) - over
	if truncateTo < 0 {
		truncateTo = 0
	}
	return fmt.Sprintf("%s.%s.%d", run.UID, metric.Name[:truncateTo], id)
}

// healthCheckIDSuffix returns the number of measurements ever taken for
// this metric + 1, used to disambiguate HealthCheck names across retries.
func healthCheckIDSuffix(run *v1alpha1.AnalysisRun, metricName string) int {
	res := analysisutil.GetResult(run, metricName)
	if res == nil {
		return 1
	}
	return int(res.Count + res.Error + 1)
}
