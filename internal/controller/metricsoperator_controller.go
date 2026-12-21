/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/openmcp-project/controller-utils/pkg/clusters"
	ctrlerrors "github.com/openmcp-project/controller-utils/pkg/errors"
	"github.com/openmcp-project/extensibility-utils/pkg/tokenrefresh"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"

	apiv1alpha1 "github.com/openmcp-project/service-provider-metrics-operator/api/v1alpha1"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/authn"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/authz"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/configmap"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/cpresources"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/flux"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/helm"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/instance"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/objectutils"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/resources"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/secret"
)

const (
	conditionReasonError = "ReconcileError"

	// progressCheckInterval is how long to wait before checking the managed resources again while Flux is
	// still working on them. Status changes of the managed resources don't trigger a reconcile. The runtime's
	// own requeue is ProviderConfig.PollInterval() today and becomes ~30m with openmcp-project/opencontrolplane-runtime#90.
	progressCheckInterval = 10 * time.Second

	// failedCheckInterval replaces progressCheckInterval once every not-ready managed resource has failed on its
	// current generation without stalling (Ready=False), e.g. a missing chart tag or a pull-secret error. Flux
	// keeps retrying those with backoff but can't fix them by itself, so polling every 10s only adds load.
	// 30s mirrors helm-controller's --requeue-dependency.
	failedCheckInterval = 30 * time.Second
)

// ErrManagedResources is an end-user facing error if errors are present in Status.Resources.
var ErrManagedResources = errors.New("resources contain reconcile errors")

// MetricsOperatorReconciler reconciles a MetricsOperator object
type MetricsOperatorReconciler struct {
	// OnboardingCluster is the cluster where this controller watches MetricsOperator resources and reacts to their changes.
	OnboardingCluster *clusters.Cluster
	// PlatformCluster is the cluster where this controller is deployed and configured.
	PlatformCluster *clusters.Cluster
	// PodNamespace is the namespace where this controller is deployed in.
	PodNamespace string
}

// CreateOrUpdate is called on every add or update event
func (r *MetricsOperatorReconciler) CreateOrUpdate(ctx context.Context, obj *apiv1alpha1.MetricsOperator, pc *apiv1alpha1.ProviderConfig, clusters clusteraccess.ClusterContext) (ctrl.Result, error) {
	serviceprovider.StatusProgressing(obj, "Reconciling", "Reconcile in progress")
	mgr, err := r.createObjectManager(ctx, obj, pc, clusters)
	if err != nil {
		serviceprovider.StatusProgressing(obj, conditionReasonError, err.Error())
		return ctrl.Result{}, ctrlerrors.IgnoreInvalidUserInput(err)
	}
	results, err := mgr.Apply(ctx)
	managedResources, working, resultContainsErrors := resultsToResources(ctx, results)
	obj.Status.Resources = managedResources
	if resultContainsErrors || err != nil {
		return ctrl.Result{}, updateStatusError(obj, resultContainsErrors, err)
	}
	return readinessResult(obj, managedResources, working), nil
}

// readinessResult returns when to check the managed resources again. It marks the MetricsOperator as
// ready once all of them are ready, and as stalled if Flux has stopped retrying one of them and no other
// resource can still change that. working reports whether Flux is still busy with any not-ready resource,
// as opposed to all of them having failed on their current generation.
func readinessResult(obj *apiv1alpha1.MetricsOperator, resources []apiv1alpha1.ManagedResource, working bool) ctrl.Result {
	switch {
	case allResourcesReady(resources):
		serviceprovider.StatusReady(obj)
		return ctrl.Result{}
	case ociRepositoryFailed(resources):
		// The HelmRelease installs from the OCIRepository, so the dependency runs source -> release.
		// A stalled source can't be cleared from downstream: a HelmRelease that is still pending is only
		// waiting on a dead source. Report the stall instead of polling it forever.
		serviceprovider.StatusProgressing(obj, "Stalled", "Managed resources are stalled and need a change to recover")
		return ctrl.Result{}
	case anyResourceWaiting(resources):
		// A resource that is still pending can clear another one's failure, e.g. a new chart version
		// from the OCIRepository makes helm-controller retry a stalled HelmRelease. Poll quickly only while
		// Flux is busy with the current generation. A resource that failed without stalling waits for a fix
		// or for Flux's next retry, so back off.
		if working {
			return ctrl.Result{RequeueAfter: progressCheckInterval}
		}
		return ctrl.Result{RequeueAfter: failedCheckInterval}
	default:
		// Flux has stopped retrying, so polling won't change anything. A spec change of the MetricsOperator
		// triggers a reconcile; otherwise the runtime's default requeue checks again.
		serviceprovider.StatusProgressing(obj, "Stalled", "Managed resources are stalled and need a change to recover")
		return ctrl.Result{}
	}
}

// Delete is called on every delete event
func (r *MetricsOperatorReconciler) Delete(ctx context.Context, obj *apiv1alpha1.MetricsOperator, pc *apiv1alpha1.ProviderConfig, clusters clusteraccess.ClusterContext) (ctrl.Result, error) {
	blockingKinds, err := cpresources.BlockingKinds(ctx, clusters.MCPCluster.Client())
	if err != nil {
		serviceprovider.StatusProgressing(obj, conditionReasonError, err.Error())
		return ctrl.Result{}, err
	}
	if len(blockingKinds) > 0 {
		msg := fmt.Sprintf("waiting for user resources to be deleted: %s", strings.Join(blockingKinds, ", "))
		serviceprovider.StatusTerminatingWithReason(obj, "UserResourcesExist", msg)
		return ctrl.Result{RequeueAfter: time.Second * 5}, nil
	}
	serviceprovider.StatusTerminating(obj)

	mgr, err := r.createObjectManager(ctx, obj, pc, clusters)
	if err != nil {
		serviceprovider.StatusProgressing(obj, conditionReasonError, err.Error())
		return ctrl.Result{}, ctrlerrors.IgnoreInvalidUserInput(err)
	}
	results, err := mgr.Delete(ctx)
	managedResources, _, resultContainsErrors := resultsToResources(ctx, results)
	obj.Status.Resources = managedResources
	if resources.AllDeleted(results) {
		return ctrl.Result{}, nil
	}
	if resultContainsErrors || err != nil {
		return ctrl.Result{}, updateStatusError(obj, resultContainsErrors, err)
	}
	return ctrl.Result{RequeueAfter: time.Second * 5}, nil
}

func updateStatusError(obj *apiv1alpha1.MetricsOperator, resourceErrors bool, err error) error {
	if resourceErrors {
		err = errors.Join(ErrManagedResources, err)
	}
	serviceprovider.StatusProgressing(obj, conditionReasonError, userErrorMessage(err))
	return ctrlerrors.IgnoreInvalidUserInput(err)
}

// userErrorMessage constructs an end-user facing error message.
func userErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	errorMessages := []string{}
	if errors.Is(err, ErrManagedResources) {
		errorMessages = append(errorMessages, ErrManagedResources.Error())
	}
	if errors.Is(err, secret.ErrSecretCleanup) {
		errorMessages = append(errorMessages, secret.ErrSecretCleanup.Error())
	}
	if errors.Is(err, configmap.ErrConfigMapCleanup) {
		errorMessages = append(errorMessages, configmap.ErrConfigMapCleanup.Error())
	}
	if len(errorMessages) == 0 {
		return err.Error()
	}
	return strings.Join(errorMessages, "; ")
}

func (r *MetricsOperatorReconciler) createObjectManager(ctx context.Context, obj *apiv1alpha1.MetricsOperator, pc *apiv1alpha1.ProviderConfig, clusters clusteraccess.ClusterContext) (resources.Manager, error) {
	tenantNamespace, moVersion, helmValues, err := r.prepareInputs(ctx, obj, pc)
	if err != nil {
		return nil, err
	}

	platformCluster := resources.NewManagedCluster(r.PlatformCluster, r.PlatformCluster.RESTConfig(), tenantNamespace, resources.PlatformCluster)
	workloadCluster := resources.NewManagedCluster(clusters.WorkloadCluster, clusters.WorkloadCluster.RESTConfig(), instance.Namespace(obj), resources.WorkloadCluster)
	cpCluster := resources.NewManagedCluster(clusters.MCPCluster, clusters.MCPCluster.RESTConfig(), flux.DefaultNamespace, resources.ControlPlane)

	mgr := resources.NewManager()
	mgr.AddCluster(platformCluster)
	mgr.AddCluster(workloadCluster)
	mgr.AddCluster(cpCluster)

	metricsNamespace := metricsOperatorNamespace(helmValues)

	moVersion, authSecretsToKeep, err := setupAuth(moVersion, workloadCluster, cpCluster, metricsNamespace)
	if err != nil {
		return nil, err
	}

	prefixedChartPullSecret, chartSecretsToKeep, err := r.syncChartPullSecret(platformCluster, moVersion.ChartPullSecret, tenantNamespace)
	if err != nil {
		return nil, err
	}

	imagePullSecretsToKeep := r.syncImagePullSecrets(workloadCluster, obj, helmValues)

	moVersion, caConfigMapsToKeep, err := r.applyCABundle(obj, pc, moVersion, workloadCluster)
	if err != nil {
		return nil, err
	}

	mgr.AddCleaner(configmap.NewConfigMapCleaner(workloadCluster, instance.Namespace(obj), caConfigMapsToKeep))
	mgr.AddCleaner(secret.NewSecretCleaner(workloadCluster, instance.Namespace(obj), append(slices.Clone(imagePullSecretsToKeep), authSecretsToKeep...)))
	mgr.AddCleaner(secret.NewSecretCleaner(platformCluster, tenantNamespace, chartSecretsToKeep))

	flux.ManageFluxResources(flux.ManageFluxResourcesParams{
		Cluster:             platformCluster,
		CPNamespace:         metricsNamespace,
		WorkloadNamespace:   instance.Namespace(obj),
		ChartPullSecretName: prefixedChartPullSecret,
		Obj:                 obj,
		Interval:            pc.PollInterval(),
		ClusterContext:      clusters,
		RequestedVersion:    moVersion,
	})

	return mgr, nil
}

func (r *MetricsOperatorReconciler) prepareInputs(ctx context.Context, obj *apiv1alpha1.MetricsOperator, pc *apiv1alpha1.ProviderConfig) (string, apiv1alpha1.MetricsOperatorVersion, *helm.HelmValues, error) {
	tenantNamespace, err := libutils.StableMCPNamespace(obj.Name, obj.Namespace)
	if err != nil {
		return "", apiv1alpha1.MetricsOperatorVersion{}, nil, fmt.Errorf("failed to determine tenant namespace: %w", err)
	}
	err = r.ensureInstanceID(ctx, obj)
	if err != nil {
		return "", apiv1alpha1.MetricsOperatorVersion{}, nil, fmt.Errorf("failed to set instance id: %w", err)
	}
	moVersion, err := selectMetricsOperatorVersion(obj.Spec.Version, pc)
	if err != nil {
		return "", apiv1alpha1.MetricsOperatorVersion{}, nil, fmt.Errorf("failed to select metrics operator version: %w", err)
	}
	helmValues, err := helm.ExtractHelmValues(moVersion.HelmValues)
	if err != nil {
		return "", apiv1alpha1.MetricsOperatorVersion{}, nil, fmt.Errorf("failed to extract helm values: %w", err)
	}
	return tenantNamespace, moVersion, helmValues, nil
}

// metricsOperatorNamespace returns the namespace of the metrics-operator on the ControlPlane cluster.
func metricsOperatorNamespace(helmValues *helm.HelmValues) string {
	if helmValues.NamespaceOverride != "" {
		return helmValues.NamespaceOverride
	}
	return flux.DefaultNamespace
}

// CPServiceAccount returns the metrics-operator ServiceAccount in the given namespace on the ControlPlane cluster.
func CPServiceAccount(metricsNamespace string) *authn.ManagedServiceAccount {
	return &authn.ManagedServiceAccount{
		NamespacedName: k8stypes.NamespacedName{
			Name:      "metrics-operator-server",
			Namespace: metricsNamespace,
		},
	}
}

// TokenBinding returns the token binding of a MetricsOperator for the token refresh controller.
// The ServiceAccount namespace depends on the Helm values of the selected version, so the ProviderConfig
// named providerName is read from the platform cluster.
func (r *MetricsOperatorReconciler) TokenBinding(providerName string) tokenrefresh.BindingFunc[*apiv1alpha1.MetricsOperator] {
	return func(ctx context.Context, obj *apiv1alpha1.MetricsOperator) (tokenrefresh.Binding, bool, error) {
		// the instance namespace is known once the MetricsOperator controller has assigned the instance ID
		if instance.GetID(obj) == "" {
			return tokenrefresh.Binding{}, false, nil
		}
		pc := &apiv1alpha1.ProviderConfig{}
		if err := r.PlatformCluster.Client().Get(ctx, k8stypes.NamespacedName{Name: providerName}, pc); err != nil {
			return tokenrefresh.Binding{}, false, fmt.Errorf("failed to get provider config %s: %w", providerName, err)
		}
		moVersion, err := selectMetricsOperatorVersion(obj.Spec.Version, pc)
		if err != nil {
			return tokenrefresh.Binding{}, false, fmt.Errorf("failed to select metrics operator version: %w", err)
		}
		helmValues, err := helm.ExtractHelmValues(moVersion.HelmValues)
		if err != nil {
			return tokenrefresh.Binding{}, false, fmt.Errorf("failed to extract helm values: %w", err)
		}
		return CPServiceAccount(metricsOperatorNamespace(helmValues)).TokenBinding(instance.Namespace(obj)), true, nil
	}
}

func setupAuth(moVersion apiv1alpha1.MetricsOperatorVersion, workloadCluster, cpCluster resources.ManagedCluster, metricsNamespace string) (apiv1alpha1.MetricsOperatorVersion, []corev1.LocalObjectReference, error) {
	cpServiceAccount := CPServiceAccount(metricsNamespace)
	cpServiceAccount.Configure(workloadCluster, cpCluster)

	var err error
	moVersion.HelmValues, err = helm.AddAuthToHelmValues(moVersion.HelmValues, cpCluster, cpServiceAccount.KubeAPIAccess())
	if err != nil {
		return moVersion, nil, fmt.Errorf("failed to inject CP auth into helm values: %w", err)
	}
	moVersion.HelmValues, err = helm.AddDefaultHelmValues(moVersion.HelmValues, metricsNamespace)
	if err != nil {
		return moVersion, nil, fmt.Errorf("failed to set default helm values: %w", err)
	}
	authz.Configure(cpCluster, cpServiceAccount)
	return moVersion, []corev1.LocalObjectReference{{Name: cpServiceAccount.KubeAPIAccess()}}, nil
}

func (r *MetricsOperatorReconciler) applyCABundle(obj *apiv1alpha1.MetricsOperator, pc *apiv1alpha1.ProviderConfig, moVersion apiv1alpha1.MetricsOperatorVersion, workloadCluster resources.ManagedCluster) (apiv1alpha1.MetricsOperatorVersion, []corev1.LocalObjectReference, error) {
	if pc.Spec.CABundleRef == nil {
		return moVersion, nil, nil
	}
	var err error
	moVersion.HelmValues, err = helm.AddCAHelmValues(moVersion.HelmValues, pc.Spec.CABundleRef)
	if err != nil {
		return moVersion, nil, fmt.Errorf("failed to add ca volume to helm values: %w", err)
	}
	configmap.ManageCaConfigMap(workloadCluster, pc.Spec.CABundleRef.LocalObjectReference, configmap.ConfigMapCopyConfig{
		SourceClient:    r.PlatformCluster.Client(),
		SourceNamespace: r.PodNamespace,
		TargetNamespace: instance.Namespace(obj),
		TargetName:      helm.CustomCABundleConfigMapName,
	})
	return moVersion, []corev1.LocalObjectReference{{Name: helm.CustomCABundleConfigMapName}}, nil
}

func (r *MetricsOperatorReconciler) syncImagePullSecrets(workloadCluster resources.ManagedCluster, obj *apiv1alpha1.MetricsOperator, helmValues *helm.HelmValues) []corev1.LocalObjectReference {
	secret.ManagePullSecrets(workloadCluster, helmValues.ImagePullSecrets, secret.SecretCopyConfig{
		SourceClient:    r.PlatformCluster.Client(),
		SourceNamespace: r.PodNamespace,
		TargetNamespace: instance.Namespace(obj),
	})
	return helmValues.ImagePullSecrets
}

func (r *MetricsOperatorReconciler) syncChartPullSecret(platformCluster resources.ManagedCluster, chartPullSecret, tenantNamespace string) (string, []corev1.LocalObjectReference, error) {
	if chartPullSecret == "" {
		return "", nil, nil
	}
	prefixedName, err := secret.PrefixSecretName(chartPullSecret)
	if err != nil {
		return "", nil, fmt.Errorf("error generating secret name: %w", err)
	}
	secret.ManagePullSecrets(platformCluster, []corev1.LocalObjectReference{
		{Name: chartPullSecret},
	}, secret.SecretCopyConfig{
		SourceClient:    r.PlatformCluster.Client(),
		SourceNamespace: r.PodNamespace,
		TargetNamespace: tenantNamespace,
		TargetName:      prefixedName,
	})
	return prefixedName, []corev1.LocalObjectReference{{Name: prefixedName}}, nil
}

func selectMetricsOperatorVersion(requestedVersion string, pc *apiv1alpha1.ProviderConfig) (apiv1alpha1.MetricsOperatorVersion, error) {
	for _, v := range pc.Spec.Versions {
		if v.Version == requestedVersion {
			return v, nil
		}
	}
	return apiv1alpha1.MetricsOperatorVersion{}, fmt.Errorf("%w: requested version (%s) is not available", ctrlerrors.ErrInvalidUserInput, requestedVersion)
}

// resultsToResources converts reconcile results into managed-resource statuses. It also reports whether Flux
// is still busy with any resource (as opposed to having failed on its current generation), which the
// readiness decision uses to choose its requeue interval, and whether any resource reconcile errored.
func resultsToResources(ctx context.Context, results []resources.Result) (managed []apiv1alpha1.ManagedResource, working, containsError bool) {
	l := log.FromContext(ctx)
	resources := make([]apiv1alpha1.ManagedResource, 0, len(results))
	for _, res := range results {
		obj := res.Object.GetObject()
		status := res.Object.GetStatus(apiv1alpha1.ResourceLocation(res.Cluster.GetClusterType()))
		resources = append(resources, apiv1alpha1.ManagedResource{
			TypedObjectReference: corev1.TypedObjectReference{
				Kind:      reflect.TypeOf(obj).Elem().Name(),
				Name:      obj.GetName(),
				Namespace: nilIfEmptyString(obj.GetNamespace()),
			},
			Phase:    status.Phase,
			Message:  status.Message,
			Location: status.Location,
		})
		if status.Working {
			working = true
		}
		if res.Error != nil {
			containsError = true
			l.Error(res.Error, "resource reconcile failed", "object", objectutils.ObjectID(obj))
		}
	}
	return resources, working, containsError
}

func nilIfEmptyString(str string) *string {
	if str == "" {
		return nil
	}
	return ptr.To(str)
}

func allResourcesReady(resources []apiv1alpha1.ManagedResource) bool {
	for _, res := range resources {
		if res.Phase != apiv1alpha1.Ready {
			return false
		}
	}
	return true
}

func ociRepositoryFailed(resources []apiv1alpha1.ManagedResource) bool {
	for _, res := range resources {
		if res.Kind == "OCIRepository" && res.Phase == apiv1alpha1.Failed {
			return true
		}
	}
	return false
}

func anyResourceWaiting(resources []apiv1alpha1.ManagedResource) bool {
	for _, res := range resources {
		if res.Phase != apiv1alpha1.Ready && res.Phase != apiv1alpha1.Failed {
			return true
		}
	}
	return false
}

func (r *MetricsOperatorReconciler) ensureInstanceID(ctx context.Context, obj *apiv1alpha1.MetricsOperator) error {
	if len(instance.GetID(obj)) == 0 {
		instance.SetID(obj, instance.GenerateID(obj))
		if err := r.OnboardingCluster.Client().Update(ctx, obj); err != nil {
			return fmt.Errorf("failed to set instance id of metrics operator resource %s/%s: %w", obj.Namespace, obj.Name, err)
		}
	}
	return nil
}
