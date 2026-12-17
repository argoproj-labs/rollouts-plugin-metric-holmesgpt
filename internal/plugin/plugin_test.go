package plugin

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"

	"github.com/argoproj-labs/rollouts-plugin-metric-holmesgpt/internal/healthcheck"
)

func newTestPlugin(t *testing.T, objs ...runtime.Object) *RpcPlugin {
	t.Helper()
	scheme := runtime.NewScheme()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{healthcheck.GroupVersionResource: "HealthCheckList"},
		objs...,
	)
	return &RpcPlugin{
		LogCtx:        *log.WithField("test", true),
		dynamicClient: client,
	}
}

func testRun(name, namespace string, uid types.UID) *v1alpha1.AnalysisRun {
	return &v1alpha1.AnalysisRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       uid,
		},
	}
}

func testMetric(t *testing.T, metricName string, config string) v1alpha1.Metric {
	t.Helper()
	return v1alpha1.Metric{
		Name: metricName,
		Provider: v1alpha1.MetricProvider{
			Plugin: map[string]json.RawMessage{
				ProviderType: json.RawMessage(config),
			},
		},
	}
}

func newHealthCheckObject(name, namespace string, uid types.UID, phase, result string, createdAt time.Time) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "holmesgpt.dev/v1alpha1",
			"kind":       "HealthCheck",
			"metadata": map[string]interface{}{
				"name":              name,
				"namespace":         namespace,
				"creationTimestamp": createdAt.UTC().Format(time.RFC3339),
				"labels": map[string]interface{}{
					AnalysisRunUIDLabelKey: string(uid),
				},
			},
			"spec": map[string]interface{}{
				"query": "is it healthy",
			},
		},
	}
	status := map[string]interface{}{}
	if phase != "" {
		status["phase"] = phase
	}
	if result != "" {
		status["result"] = result
	}
	if len(status) > 0 {
		_ = unstructured.SetNestedMap(obj.Object, status, "status")
	}
	return obj
}

func TestRun_CreatesHealthCheck(t *testing.T) {
	p := newTestPlugin(t)
	run := testRun("my-run", "default", types.UID("uid-1"))
	metric := testMetric(t, "holmesgpt-check", `{"query":"is the app healthy?","timeout":45,"mode":"monitor"}`)

	measurement := p.Run(run, metric)

	require.Equal(t, v1alpha1.AnalysisPhaseRunning, measurement.Phase)
	require.NotNil(t, measurement.StartedAt)
	require.NotNil(t, measurement.ResumeAt)
	name := measurement.Metadata[HealthCheckNameKey]
	namespace := measurement.Metadata[HealthCheckNamespaceKey]
	require.NotEmpty(t, name)
	assert.Equal(t, "default", namespace)

	obj, err := p.dynamicClient.Resource(healthcheck.GroupVersionResource).Namespace(namespace).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	query, _, _ := unstructured.NestedString(obj.Object, "spec", "query")
	assert.Contains(t, query, "is the app healthy?")
	timeout, _, _ := unstructured.NestedInt64(obj.Object, "spec", "timeout")
	assert.Equal(t, int64(45), timeout)
	assert.Equal(t, string(run.UID), obj.GetLabels()[AnalysisRunUIDLabelKey])
}

func TestRun_InjectsRolloutContext(t *testing.T) {
	isController := true
	run := testRun("my-rollout-abc123-2-0", "default", types.UID("uid-1"))
	run.OwnerReferences = []metav1.OwnerReference{
		{Kind: "Rollout", Name: "my-rollout", Controller: &isController},
	}
	run.CreationTimestamp = metav1.NewTime(time.Date(2026, 7, 5, 12, 0, 0, 0, time.UTC))
	run.Annotations = map[string]string{revisionAnnotationKey: "7"}
	run.Labels = map[string]string{
		// rollouts-internal labels (should be excluded from the app selector)
		v1alpha1.RolloutTypeLabel:             v1alpha1.RolloutTypeStepLabel,
		v1alpha1.RolloutCanaryStepIndexLabel:  "2",
		v1alpha1.DefaultRolloutUniqueLabelKey: "abc123",
		v1alpha1.LabelKeyControllerInstanceID: "controller-1",
		// app selector labels (copied from the Rollout's spec.selector.matchLabels)
		"app":  "events-system",
		"tier": "backend",
	}
	metric := testMetric(t, "holmesgpt-check", `{"query":"Is it healthy?"}`)

	p := newTestPlugin(t)
	measurement := p.Run(run, metric)
	require.Equal(t, v1alpha1.AnalysisPhaseRunning, measurement.Phase)

	name := measurement.Metadata[HealthCheckNameKey]
	obj, err := p.dynamicClient.Resource(healthcheck.GroupVersionResource).Namespace("default").Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	query, _, _ := unstructured.NestedString(obj.Object, "spec", "query")
	assert.Contains(t, query, "my-rollout")
	assert.Contains(t, query, "canary analysis step #2")
	assert.Contains(t, query, "gates this rollout")
	assert.Contains(t, query, "revision 7")
	assert.Contains(t, query, "2026-07-05T12:00:00Z")
	assert.Contains(t, query, "check attempt 1")
	// deterministic, sorted app selector with internal labels excluded, plus hash clauses
	assert.Contains(t, query, "New/canary pods: app=events-system,tier=backend,rollouts-pod-template-hash=abc123")
	assert.Contains(t, query, "Old/stable pods: app=events-system,tier=backend,rollouts-pod-template-hash!=abc123")
	assert.NotContains(t, query, "controller-instance-id")
	assert.NotContains(t, query, "rollout-type=")
	// generic verdict calibration injected once, not expected in the query itself
	assert.Contains(t, query, "do not spend tool calls re-discovering them")
	assert.Contains(t, query, "materially worse than the stable version")
	assert.Contains(t, query, "Is it healthy?")
}

func TestRun_DryRunContext(t *testing.T) {
	run := testRun("my-run", "default", types.UID("uid-1"))
	run.Spec.DryRun = []v1alpha1.DryRun{{MetricName: ".*"}}
	metric := testMetric(t, "holmesgpt-check", `{"query":"Is it healthy?"}`)

	p := newTestPlugin(t)
	measurement := p.Run(run, metric)
	require.Equal(t, v1alpha1.AnalysisPhaseRunning, measurement.Phase)

	name := measurement.Metadata[HealthCheckNameKey]
	obj, err := p.dynamicClient.Resource(healthcheck.GroupVersionResource).Namespace("default").Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	query, _, _ := unstructured.NestedString(obj.Object, "spec", "query")
	assert.Contains(t, query, "does NOT gate the rollout")
	assert.NotContains(t, query, "may trigger an automatic rollback")
	// dry-run: the "materially worse / fail only then" calibration is omitted
	assert.NotContains(t, query, "materially worse than the stable version")
}

func TestRun_MissingQuery(t *testing.T) {
	p := newTestPlugin(t)
	run := testRun("my-run", "default", types.UID("uid-1"))
	metric := testMetric(t, "holmesgpt-check", `{}`)

	measurement := p.Run(run, metric)

	assert.Equal(t, v1alpha1.AnalysisPhaseError, measurement.Phase)
}

func TestRun_AlreadyExistsSameOwner(t *testing.T) {
	run := testRun("my-run", "default", types.UID("uid-1"))
	metric := testMetric(t, "holmesgpt-check", `{"query":"is it healthy?"}`)
	existingName := newHealthCheckName(run, metric)
	existing := newHealthCheckObject(existingName, "default", run.UID, "", "", time.Now())

	p := newTestPlugin(t, existing)
	measurement := p.Run(run, metric)

	require.Equal(t, v1alpha1.AnalysisPhaseRunning, measurement.Phase)
	assert.Equal(t, existingName, measurement.Metadata[HealthCheckNameKey])
}

func TestResume_PhaseMapping(t *testing.T) {
	tests := []struct {
		name          string
		phase, result string
		expectedPhase v1alpha1.AnalysisPhase
	}{
		{"completed pass", "Completed", "pass", v1alpha1.AnalysisPhaseSuccessful},
		{"completed fail", "Completed", "fail", v1alpha1.AnalysisPhaseFailed},
		{"completed error result", "Completed", "error", v1alpha1.AnalysisPhaseError},
		{"operator failed", "Failed", "", v1alpha1.AnalysisPhaseError},
		{"still pending", "Pending", "", v1alpha1.AnalysisPhaseRunning},
		{"still running", "Running", "", v1alpha1.AnalysisPhaseRunning},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := testRun("my-run", "default", types.UID("uid-1"))
			metric := testMetric(t, "holmesgpt-check", `{"query":"is it healthy?","pollIntervalSeconds":5,"timeout":60}`)
			obj := newHealthCheckObject("hc-1", "default", run.UID, tt.phase, tt.result, time.Now())
			p := newTestPlugin(t, obj)

			startedAt := metav1.Now()
			measurement := v1alpha1.Measurement{
				Phase:     v1alpha1.AnalysisPhaseRunning,
				StartedAt: &startedAt,
				Metadata: map[string]string{
					HealthCheckNameKey:      "hc-1",
					HealthCheckNamespaceKey: "default",
				},
			}

			result := p.Resume(run, metric, measurement)
			assert.Equal(t, tt.expectedPhase, result.Phase)
			if result.Phase.Completed() {
				assert.NotNil(t, result.FinishedAt)
			} else {
				assert.NotNil(t, result.ResumeAt)
			}
		})
	}
}

func TestResume_TimeoutSafetyValve(t *testing.T) {
	run := testRun("my-run", "default", types.UID("uid-1"))
	metric := testMetric(t, "holmesgpt-check", `{"query":"is it healthy?","timeout":10}`)
	obj := newHealthCheckObject("hc-1", "default", run.UID, "Running", "", time.Now())
	p := newTestPlugin(t, obj)

	longAgo := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	measurement := v1alpha1.Measurement{
		Phase:     v1alpha1.AnalysisPhaseRunning,
		StartedAt: &longAgo,
		Metadata: map[string]string{
			HealthCheckNameKey:      "hc-1",
			HealthCheckNamespaceKey: "default",
		},
	}

	result := p.Resume(run, metric, measurement)
	assert.Equal(t, v1alpha1.AnalysisPhaseError, result.Phase)
	assert.NotNil(t, result.FinishedAt)
}

func withMetric(obj *unstructured.Unstructured, metricName string) *unstructured.Unstructured {
	obj.SetAnnotations(map[string]string{AnalysisRunMetricAnnotationKey: metricName})
	return obj
}

func healthCheckNames(t *testing.T, p *RpcPlugin, namespace string) []string {
	t.Helper()
	list, err := p.dynamicClient.Resource(healthcheck.GroupVersionResource).Namespace(namespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	names := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		names = append(names, item.GetName())
	}
	return names
}

func TestGarbageCollect_RespectsLimit(t *testing.T) {
	run := testRun("my-run", "default", types.UID("uid-1"))
	metric := testMetric(t, "holmesgpt-check", `{"query":"is it healthy?"}`)

	base := time.Now().Add(-1 * time.Hour)
	p := newTestPlugin(t,
		withMetric(newHealthCheckObject("hc-1", "default", run.UID, "Completed", "pass", base), metric.Name),
		withMetric(newHealthCheckObject("hc-2", "default", run.UID, "Completed", "pass", base.Add(1*time.Minute)), metric.Name),
		withMetric(newHealthCheckObject("hc-3", "default", run.UID, "Completed", "pass", base.Add(2*time.Minute)), metric.Name),
	)

	rpcErr := p.GarbageCollect(run, metric, 1)
	require.False(t, rpcErr.HasError())
	assert.Equal(t, []string{"hc-3"}, healthCheckNames(t, p, "default"))
}

func TestGarbageCollect_KeepsOtherMetrics(t *testing.T) {
	run := testRun("my-run", "default", types.UID("uid-1"))
	metric := testMetric(t, "fast-check", `{"query":"is it healthy?"}`)

	// The slow check is older than both fast checks and still running.
	base := time.Now().Add(-1 * time.Hour)
	p := newTestPlugin(t,
		withMetric(newHealthCheckObject("slow-1", "default", run.UID, "Running", "", base), "slow-check"),
		withMetric(newHealthCheckObject("fast-1", "default", run.UID, "Completed", "pass", base.Add(1*time.Minute)), metric.Name),
		withMetric(newHealthCheckObject("fast-2", "default", run.UID, "Completed", "pass", base.Add(2*time.Minute)), metric.Name),
	)

	rpcErr := p.GarbageCollect(run, metric, 1)
	require.False(t, rpcErr.HasError())
	assert.ElementsMatch(t, []string{"slow-1", "fast-2"}, healthCheckNames(t, p, "default"))
}

func TestGarbageCollect_ListsOnlyTheHealthCheckNamespace(t *testing.T) {
	tests := []struct {
		name, config, namespace string
	}{
		{"analysisrun namespace by default", `{"query":"is it healthy?"}`, "default"},
		{"namespace from the config", `{"query":"is it healthy?","namespace":"holmes"}`, "holmes"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := testRun("my-run", "default", types.UID("uid-1"))
			metric := testMetric(t, "holmesgpt-check", tt.config)

			base := time.Now().Add(-1 * time.Hour)
			p := newTestPlugin(t,
				withMetric(newHealthCheckObject("hc-1", tt.namespace, run.UID, "Completed", "pass", base), metric.Name),
				withMetric(newHealthCheckObject("hc-2", tt.namespace, run.UID, "Completed", "pass", base.Add(1*time.Minute)), metric.Name),
			)
			// Behave like a namespaced Role: refuse lists outside tt.namespace.
			p.dynamicClient.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "healthchecks", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.GetNamespace() != tt.namespace {
					return true, nil, k8serrors.NewForbidden(healthcheck.GroupVersionResource.GroupResource(), "", nil)
				}
				return false, nil, nil
			})

			rpcErr := p.GarbageCollect(run, metric, 1)
			require.False(t, rpcErr.HasError(), rpcErr.ErrorString)
			assert.Equal(t, []string{"hc-2"}, healthCheckNames(t, p, tt.namespace))
		})
	}
}

func TestNewHealthCheckName_TruncatesToDNSLimit(t *testing.T) {
	run := testRun("my-run", "default", types.UID("11111111-1111-1111-1111-111111111111"))
	longMetricName := ""
	for i := 0; i < 100; i++ {
		longMetricName += "a"
	}
	metric := v1alpha1.Metric{Name: longMetricName}

	name := newHealthCheckName(run, metric)
	assert.LessOrEqual(t, len(name), 63)
}
