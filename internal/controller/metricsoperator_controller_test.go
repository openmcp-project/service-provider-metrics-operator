package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/openmcp-project/controller-utils/pkg/clusters"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/meta/testrestmapper"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiv1alpha1 "github.com/openmcp-project/service-provider-metrics-operator/api/v1alpha1"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/cpresources"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/flux"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/helm"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/instance"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/resources"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/secret"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/testutils"
)

const (
	version1  = "v1.0.0"
	version2  = "v2.0.0"
	openmcpNS = "openmcp-system"
)

// onboardingScheme includes MetricsOperator so the fake onboarding client accepts it.
func onboardingScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = apiv1alpha1.AddToScheme(s)
	return s
}

// hideCrdInterceptor hides listed Kinds from the REST mapper, simulating absent CRDs.
func hideCrdInterceptor(hiddenCRDs ...string) interceptor.Funcs {
	return interceptor.Funcs{
		List: func(ctx context.Context, client client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			gvk := list.GetObjectKind().GroupVersionKind()
			if slices.Contains(hiddenCRDs, gvk.Kind) {
				return &meta.NoKindMatchError{GroupKind: gvk.GroupKind()}
			}
			return client.List(ctx, list, opts...)
		},
	}
}

func cpClientWith(objs ...client.ObjectList) *clusters.Cluster {
	cl := fake.NewClientBuilder().WithLists(objs...).Build()
	return clusters.NewTestClusterFromClient("cp", cl)
}

func cpClientNoCRDs() *clusters.Cluster {
	cl := fake.NewClientBuilder().WithInterceptorFuncs(hideCrdInterceptor("MetricList", "ManagedMetricList")).Build()
	return clusters.NewTestClusterFromClient("cp", cl)
}

func onboardingClient(objs ...client.Object) *clusters.Cluster {
	onboardingRestMapper := testrestmapper.TestOnlyStaticRESTMapper(onboardingScheme())
	onboardingClient := fake.NewClientBuilder().WithRESTMapper(onboardingRestMapper).WithScheme(onboardingScheme()).WithObjects(objs...).Build()
	return clusters.NewTestClusterFromClient("onboarding", onboardingClient)
}

func metricOnCP(ns, name string) client.ObjectList {
	u := unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group: cpresources.MetricsGroup, Version: cpresources.MetricsVersion, Kind: "Metric",
	})
	u.SetNamespace(ns)
	u.SetName(name)
	return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{u}}
}

// moWithInstanceID returns a MetricsOperator with an instance ID pre-set so that
// ensureInstanceID skips the Update call and avoids needing a real OnboardingCluster.
func moWithInstanceID() *apiv1alpha1.MetricsOperator {
	obj := &apiv1alpha1.MetricsOperator{}
	obj.Name = "test"
	obj.Namespace = "default"
	instance.SetID(obj, instance.GenerateID(obj))
	return obj
}

func TestDelete_BlockedWhileMetricCRsExist(t *testing.T) {
	obj := &apiv1alpha1.MetricsOperator{}
	obj.Name = "test"
	obj.Namespace = "default"

	r := &MetricsOperatorReconciler{OnboardingCluster: onboardingClient(obj)}

	cp := cpClientWith(metricOnCP("default", "my-metric"))
	result, err := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusteraccess.ClusterContext{
		MCPCluster: cp,
	})

	require.NoError(t, err)
	assert.Greater(t, result.RequeueAfter.Seconds(), float64(0), "must requeue while CRs exist")

	// condition must name the blocking kind
	conditions := meta.FindStatusCondition(obj.Status.Conditions, serviceprovider.ServiceProviderConditionReady)
	assert.Equal(t, "waiting for user resources to be deleted: Metric", conditions.Message)
}

func TestDelete_ProceedsWhenNoCRDsInstalled(t *testing.T) {
	// Guard passes (no CRDs) → createObjectManager is reached, which will error due to missing
	// platform/workload clusters. That error is fine — we only care the guard didn't block.
	obj := moWithInstanceID()

	r := &MetricsOperatorReconciler{OnboardingCluster: onboardingClient()}

	cp := cpClientNoCRDs()
	result, _ := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusteraccess.ClusterContext{
		MCPCluster: cp,
	})

	assert.Equal(t, ctrl.Result{}, result, "guard must not block when CRDs are absent")
}

func TestDelete_ProceedsWhenNoMetricCRs(t *testing.T) {
	obj := moWithInstanceID()
	onboarding := clusters.NewTestClusterFromClient("onboarding",
		fake.NewClientBuilder().WithRESTMapper(
			testrestmapper.TestOnlyStaticRESTMapper(onboardingScheme()),
		).WithScheme(onboardingScheme()).WithObjects(obj).Build(),
	)
	r := &MetricsOperatorReconciler{OnboardingCluster: onboarding}

	cp := cpClientWith() // CRDs present but no CRs
	result, _ := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusteraccess.ClusterContext{
		MCPCluster: cp,
	})

	assert.Equal(t, ctrl.Result{}, result, "guard must not block when no CRs exist")
}

func TestSelectVersion(t *testing.T) {
	pc := &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{
			Versions: []apiv1alpha1.MetricsOperatorVersion{
				{Version: version1, ChartVersion: version1, ChartURL: new("oci://example.com/chart")},
				{Version: version2, ChartVersion: version2, ChartURL: new("oci://example.com/chart")},
			},
		},
	}

	t.Run("found", func(t *testing.T) {
		v, err := selectMetricsOperatorVersion(version1, pc)
		require.NoError(t, err)
		assert.Equal(t, version1, v.Version)
		assert.Equal(t, version1, v.ChartVersion)
	})

	t.Run("not found returns invalid user input error", func(t *testing.T) {
		_, err := selectMetricsOperatorVersion("v9.9.9", pc)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "v9.9.9")
	})
}

func TestTokenBinding(t *testing.T) {
	const providerName = "metrics-operator"
	providerConfig := func() *apiv1alpha1.ProviderConfig {
		return &apiv1alpha1.ProviderConfig{
			ObjectMeta: metav1.ObjectMeta{Name: providerName},
			Spec: apiv1alpha1.ProviderConfigSpec{
				Versions: []apiv1alpha1.MetricsOperatorVersion{
					{Version: version1, ChartVersion: version1, ChartURL: new("oci://example.com/chart")},
					{Version: version2, ChartVersion: version2, ChartURL: new("oci://example.com/chart"),
						HelmValues: &apiextensionsv1.JSON{Raw: []byte(`{"namespaceOverride": "custom-ns"}`)}},
				},
			},
		}
	}
	tests := []struct {
		name          string
		obj           func() *apiv1alpha1.MetricsOperator
		pc            *apiv1alpha1.ProviderConfig
		wantOK        bool
		wantErr       bool
		wantNamespace string
	}{
		{
			name: "no instance ID is not ready",
			obj: func() *apiv1alpha1.MetricsOperator {
				return &apiv1alpha1.MetricsOperator{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
			},
			pc: providerConfig(),
		},
		{
			name: "default namespace",
			obj: func() *apiv1alpha1.MetricsOperator {
				obj := moWithInstanceID()
				obj.Spec.Version = version1
				return obj
			},
			pc:            providerConfig(),
			wantOK:        true,
			wantNamespace: flux.DefaultNamespace,
		},
		{
			name: "namespace override from the selected version",
			obj: func() *apiv1alpha1.MetricsOperator {
				obj := moWithInstanceID()
				obj.Spec.Version = version2
				return obj
			},
			pc:            providerConfig(),
			wantOK:        true,
			wantNamespace: "custom-ns",
		},
		{
			name: "missing provider config returns an error",
			obj: func() *apiv1alpha1.MetricsOperator {
				obj := moWithInstanceID()
				obj.Spec.Version = version1
				return obj
			},
			wantErr: true,
		},
		{
			name: "unknown version returns an error",
			obj: func() *apiv1alpha1.MetricsOperator {
				obj := moWithInstanceID()
				obj.Spec.Version = "v9.9.9"
				return obj
			},
			pc:      providerConfig(),
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objs []client.Object
			if tt.pc != nil {
				objs = append(objs, tt.pc)
			}
			r := &MetricsOperatorReconciler{PlatformCluster: testutils.CreateTestClusterWithClient(t, "platform", objs...)}
			obj := tt.obj()

			binding, ok, err := r.TokenBinding(providerName)(context.Background(), obj)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantOK, ok)
			if !tt.wantOK {
				return
			}
			assert.Equal(t, k8stypes.NamespacedName{Name: "metrics-operator-server", Namespace: tt.wantNamespace}, binding.ServiceAccount)
			assert.Equal(t, k8stypes.NamespacedName{Name: "kube-api-access-metrics-operator-server", Namespace: instance.Namespace(obj)}, binding.Secret)
		})
	}
}

func TestManagePullSecrets_SyncsImagePullSecretToWorkloadCluster(t *testing.T) {
	sourceSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pull-secret", Namespace: openmcpNS},
		Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{}}`)},
		Type:       corev1.SecretTypeDockerConfigJson,
	}

	obj := moWithInstanceID()
	obj.Spec.Version = version1

	platformCluster := testutils.CreateTestClusterWithClient(t, "platform", sourceSecret).WithRESTConfig(&rest.Config{Host: "https://platform:6443"})
	workloadCluster := testutils.CreateTestClusterWithClient(t, "workload").WithRESTConfig(&rest.Config{Host: "https://workload:6443"})
	cpCluster := testutils.CreateTestClusterWithClient(t, "cp").WithRESTConfig(&rest.Config{Host: "https://cp:6443"})

	r := &MetricsOperatorReconciler{
		OnboardingCluster: onboardingClient(),
		PlatformCluster:   platformCluster,
		PodNamespace:      openmcpNS,
	}

	helmValuesJSON := `{"imagePullSecrets":[{"name":"test-pull-secret"}]}`
	pc := &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{
			Versions: []apiv1alpha1.MetricsOperatorVersion{
				{
					Version:      version1,
					ChartVersion: version1,
					ChartURL:     new("oci://example.com/chart"),
					HelmValues:   &apiextensionsv1.JSON{Raw: []byte(helmValuesJSON)},
				},
			},
		},
	}

	mgr, err := r.createObjectManager(context.Background(), obj, pc, clusteraccess.ClusterContext{
		WorkloadCluster: workloadCluster,
		MCPCluster:      cpCluster,
	})
	require.NoError(t, err)
	_, err = mgr.Apply(context.Background())
	require.NoError(t, err)

	targetSecret := &corev1.Secret{}
	err = workloadCluster.Client().Get(context.Background(), client.ObjectKey{
		Name:      "test-pull-secret",
		Namespace: instance.Namespace(obj),
	}, targetSecret)
	require.NoError(t, err)
	assert.Equal(t, sourceSecret.Data, targetSecret.Data)
}

func TestManagePullSecrets_SyncsChartPullSecretToPlatformCluster(t *testing.T) {
	sourceSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "registry-credentials", Namespace: openmcpNS},
		Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{}}`)},
		Type:       corev1.SecretTypeDockerConfigJson,
	}

	obj := moWithInstanceID()
	obj.Spec.Version = version1

	platformCluster := testutils.CreateTestClusterWithClient(t, "platform", sourceSecret).WithRESTConfig(&rest.Config{Host: "https://platform:6443"})
	workloadCluster := testutils.CreateTestClusterWithClient(t, "workload").WithRESTConfig(&rest.Config{Host: "https://workload:6443"})
	cpCluster := testutils.CreateTestClusterWithClient(t, "cp").WithRESTConfig(&rest.Config{Host: "https://cp:6443"})

	r := &MetricsOperatorReconciler{
		OnboardingCluster: onboardingClient(),
		PlatformCluster:   platformCluster,
		PodNamespace:      openmcpNS,
	}

	pc := &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{
			Versions: []apiv1alpha1.MetricsOperatorVersion{
				{
					Version:         version1,
					ChartVersion:    version1,
					ChartURL:        new("oci://example.com/chart"),
					ChartPullSecret: "registry-credentials",
				},
			},
		},
	}

	mgr, err := r.createObjectManager(context.Background(), obj, pc, clusteraccess.ClusterContext{
		WorkloadCluster: workloadCluster,
		MCPCluster:      cpCluster,
	})
	require.NoError(t, err)
	_, err = mgr.Apply(context.Background())
	require.NoError(t, err)

	prefixedName, err := secret.PrefixSecretName("registry-credentials")
	require.NoError(t, err)
	tenantNamespace, err := libutils.StableMCPNamespace(obj.Name, obj.Namespace)
	require.NoError(t, err)

	targetSecret := &corev1.Secret{}
	err = platformCluster.Client().Get(context.Background(), client.ObjectKey{
		Name:      prefixedName,
		Namespace: tenantNamespace,
	}, targetSecret)
	require.NoError(t, err)
	assert.Equal(t, sourceSecret.Data, targetSecret.Data)
}

func TestManageCaConfigMap_SyncsCaConfigMapToWorkloadCluster(t *testing.T) {
	sourceConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "ca-bundle", Namespace: openmcpNS},
		Data:       map[string]string{"ca.crt": "dummy-ca-cert"},
	}

	obj := moWithInstanceID()
	obj.Spec.Version = "v1.0.0"

	platformCluster := testutils.CreateTestClusterWithClient(t, "platform", sourceConfigMap).WithRESTConfig(&rest.Config{Host: "https://platform:6443"})
	workloadCluster := testutils.CreateTestClusterWithClient(t, "workload").WithRESTConfig(&rest.Config{Host: "https://workload:6443"})
	cpCluster := testutils.CreateTestClusterWithClient(t, "cp").WithRESTConfig(&rest.Config{Host: "https://cp:6443"})

	r := &MetricsOperatorReconciler{
		OnboardingCluster: onboardingClient(),
		PlatformCluster:   platformCluster,
		PodNamespace:      openmcpNS,
	}

	pc := &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{
			CABundleRef: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "ca-bundle"},
				Key:                  "ca.crt",
			},
			Versions: []apiv1alpha1.MetricsOperatorVersion{
				{
					Version:      "v1.0.0",
					ChartVersion: "v1.0.0",
					ChartURL:     new("oci://example.com/chart"),
				},
			},
		},
	}

	mgr, err := r.createObjectManager(context.Background(), obj, pc, clusteraccess.ClusterContext{
		WorkloadCluster: workloadCluster,
		MCPCluster:      cpCluster,
	})
	require.NoError(t, err)
	_, err = mgr.Apply(context.Background())
	require.NoError(t, err)

	targetConfigMap := &corev1.ConfigMap{}
	err = workloadCluster.Client().Get(context.Background(), client.ObjectKey{
		Name:      helm.CustomCABundleConfigMapName,
		Namespace: instance.Namespace(obj),
	}, targetConfigMap)
	require.NoError(t, err)
	assert.Equal(t, sourceConfigMap.Data, targetConfigMap.Data)
}

// tokenIssuingInterceptor answers TokenRequests for ServiceAccounts, which the fake client doesn't do on its own.
func tokenIssuingInterceptor() interceptor.Funcs {
	return interceptor.Funcs{
		SubResourceCreate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
			tr, ok := subResource.(*authenticationv1.TokenRequest)
			if !ok || subResourceName != "token" {
				return c.SubResource(subResourceName).Create(ctx, obj, subResource, opts...)
			}
			tr.Status.Token = "token"
			tr.Status.ExpirationTimestamp = metav1.NewTime(time.Now().Add(time.Hour))
			return nil
		},
	}
}

func TestCreateOrUpdate_RequeuesWhileProgressing(t *testing.T) {
	restConfig := &rest.Config{Host: "https://cluster.example.com", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("ca")}}
	platform := testutils.CreateTestClusterWithClient(t, "platform").WithRESTConfig(restConfig)
	workload := testutils.CreateTestClusterWithClient(t, "workload").WithRESTConfig(restConfig)
	// The ServiceAccount exists already: on the first reconcile the token Secret on the workload cluster is
	// reconciled before the ServiceAccount on the ControlPlane.
	cpClient := fake.NewClientBuilder().
		WithObjects(&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: CPServiceAccount(flux.DefaultNamespace).Name, Namespace: flux.DefaultNamespace}}).
		WithInterceptorFuncs(tokenIssuingInterceptor()).
		Build()
	cp := clusters.NewTestClusterFromClient("cp", cpClient).WithRESTConfig(restConfig)

	r := &MetricsOperatorReconciler{OnboardingCluster: onboardingClient(), PlatformCluster: platform, PodNamespace: openmcpNS}
	obj := moWithInstanceID()
	obj.Spec.Version = version1
	pc := &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{
			Versions: []apiv1alpha1.MetricsOperatorVersion{{Version: version1, ChartVersion: version1, ChartURL: new("oci://example.com/chart")}},
		},
	}

	// Flux hasn't reconciled the new HelmReleases yet, so the managed resources are not ready.
	res, err := r.CreateOrUpdate(context.Background(), obj, pc, clusteraccess.ClusterContext{MCPCluster: cp, WorkloadCluster: workload})
	require.NoError(t, err)
	assert.Equal(t, progressCheckInterval, res.RequeueAfter)
	assert.Equal(t, serviceprovider.StatusPhaseProgressing, obj.Status.Phase)
}

// ociRepository returns the managed OCIRepository in the given phase.
func ociRepository(phase apiv1alpha1.InstancePhase) apiv1alpha1.ManagedResource {
	return apiv1alpha1.ManagedResource{TypedObjectReference: corev1.TypedObjectReference{Kind: "OCIRepository"}, Phase: phase}
}

// helmRelease returns the managed HelmRelease in the given phase.
func helmRelease(phase apiv1alpha1.InstancePhase) apiv1alpha1.ManagedResource {
	return apiv1alpha1.ManagedResource{TypedObjectReference: corev1.TypedObjectReference{Kind: "HelmRelease"}, Phase: phase}
}

func TestReadinessResult(t *testing.T) {
	tests := []struct {
		name             string
		resources        []apiv1alpha1.ManagedResource
		working          bool
		wantRequeueAfter time.Duration
		wantReason       string
	}{
		{
			name:       "all ready",
			resources:  []apiv1alpha1.ManagedResource{{Phase: apiv1alpha1.Ready}, {Phase: apiv1alpha1.Ready}},
			wantReason: "ReconcileSuccess",
		},
		{
			name:             "one pending while working",
			resources:        []apiv1alpha1.ManagedResource{{Phase: apiv1alpha1.Ready}, {Phase: apiv1alpha1.Pending}},
			working:          true,
			wantRequeueAfter: progressCheckInterval,
			wantReason:       "Reconciling",
		},
		{
			// Flux failed the current generation without stalling; polling every 10s won't fix it, so back off.
			name:             "pending failure backs off",
			resources:        []apiv1alpha1.ManagedResource{ociRepository(apiv1alpha1.Ready), helmRelease(apiv1alpha1.Pending)},
			working:          false,
			wantRequeueAfter: failedCheckInterval,
			wantReason:       "Reconciling",
		},
		{
			// Same phases, but Flux is still busy with the pending resource, so keep checking quickly.
			name:             "pending while working requeues fast",
			resources:        []apiv1alpha1.ManagedResource{ociRepository(apiv1alpha1.Ready), helmRelease(apiv1alpha1.Pending)},
			working:          true,
			wantRequeueAfter: progressCheckInterval,
			wantReason:       "Reconciling",
		},
		{
			name:       "stalled HelmRelease",
			resources:  []apiv1alpha1.ManagedResource{ociRepository(apiv1alpha1.Ready), helmRelease(apiv1alpha1.Failed)},
			wantReason: "Stalled",
		},
		{
			name:             "stalled HelmRelease while the OCIRepository is pending",
			resources:        []apiv1alpha1.ManagedResource{ociRepository(apiv1alpha1.Pending), helmRelease(apiv1alpha1.Failed)},
			working:          true,
			wantRequeueAfter: progressCheckInterval,
			wantReason:       "Reconciling",
		},
		{
			name:       "stalled OCIRepository while the HelmRelease is pending",
			resources:  []apiv1alpha1.ManagedResource{ociRepository(apiv1alpha1.Failed), helmRelease(apiv1alpha1.Pending)},
			wantReason: "Stalled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := &apiv1alpha1.MetricsOperator{}
			serviceprovider.StatusProgressing(obj, "Reconciling", "Reconcile in progress")
			res := readinessResult(obj, tt.resources, tt.working)
			assert.Equal(t, tt.wantRequeueAfter, res.RequeueAfter)
			if tt.wantReason != "" {
				cond := meta.FindStatusCondition(obj.Status.Conditions, serviceprovider.ServiceProviderConditionReady)
				require.NotNil(t, cond)
				assert.Equal(t, tt.wantReason, cond.Reason)
			}
		})
	}
}

// TestReadinessResult_FluxConditions feeds the condition sets Flux actually leaves on the objects through the
// real status functions into readinessResult. A failure without stalling keeps Reconciling=True; only Ready
// tells busy (Unknown) from failed (False).
func TestReadinessResult_FluxConditions(t *testing.T) {
	const (
		currentRevision = "1.0.0@sha256:current"
		currentDigest   = "sha256:current"
	)
	readyConditions := []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue}}
	// helm-controller after an install failure with retries left.
	hrFailedConditions := []metav1.Condition{
		{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "InstallFailed", Message: "boom"},
		{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingWithRetryReason},
	}
	// helm-controller while it runs an upgrade.
	hrBusyConditions := []metav1.Condition{
		{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: fluxmeta.ProgressingReason, Message: "Running 'upgrade' action"},
		{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingReason},
	}
	// source-controller after a failed fetch of a missing tag, and helm-controller waiting for that source.
	ociFetchFailedConditions := []metav1.Condition{
		{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Reason: sourcev1.ReadOperationFailedReason, Message: "tag not found"},
		{Type: sourcev1.FetchFailedCondition, Status: metav1.ConditionTrue, Reason: sourcev1.ReadOperationFailedReason},
		{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingWithRetryReason},
	}
	hrSourceNotReadyConditions := []metav1.Condition{
		{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "SourceNotReady", Message: "source not ready"},
		{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingReason, Message: "Fulfilling prerequisites"},
	}
	tests := []struct {
		name             string
		ociConditions    []metav1.Condition
		ociRevision      string
		hrConditions     []metav1.Condition
		hrDigest         string
		wantRequeueAfter time.Duration
	}{
		{
			name:             "HelmRelease failed on the current chart without stalling backs off",
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     hrFailedConditions,
			hrDigest:         currentDigest,
			wantRequeueAfter: failedCheckInterval,
		},
		{
			name:             "HelmRelease upgrading the current chart requeues fast",
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     hrBusyConditions,
			hrDigest:         currentDigest,
			wantRequeueAfter: progressCheckInterval,
		},
		{
			// A typo'd chart version: the OCIRepository can't fetch the tag and the HelmRelease waits for it.
			name:             "missing chart tag backs off",
			ociConditions:    ociFetchFailedConditions,
			hrConditions:     hrSourceNotReadyConditions,
			wantRequeueAfter: failedCheckInterval,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := resources.NewManagedCluster(nil, nil, "tenant", resources.PlatformCluster)
			flux.ManageFluxResources(flux.ManageFluxResourcesParams{Cluster: cluster})
			objects := cluster.GetObjects()
			require.Len(t, objects, 2)
			repo, ok := objects[0].GetObject().(*sourcev1.OCIRepository)
			require.True(t, ok)
			hr, ok := objects[1].GetObject().(*helmv2.HelmRelease)
			require.True(t, ok)
			repo.Status.Conditions = tt.ociConditions
			if tt.ociRevision != "" {
				repo.Status.Artifact = &fluxmeta.Artifact{Revision: tt.ociRevision}
			}
			hr.Status.Conditions = tt.hrConditions
			hr.Status.LastAttemptedRevisionDigest = tt.hrDigest

			results := make([]resources.Result, 0, len(objects))
			for _, o := range objects {
				results = append(results, resources.Result{Object: o, Cluster: cluster})
			}
			managed, working, containsError := resultsToResources(context.Background(), results)
			require.False(t, containsError)

			obj := &apiv1alpha1.MetricsOperator{}
			serviceprovider.StatusProgressing(obj, "Reconciling", "Reconcile in progress")
			res := readinessResult(obj, managed, working)
			assert.Equal(t, tt.wantRequeueAfter, res.RequeueAfter)
			assert.Equal(t, serviceprovider.StatusPhaseProgressing, obj.Status.Phase)
		})
	}
}
