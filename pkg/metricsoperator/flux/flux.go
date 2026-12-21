package flux

import (
	"context"
	"fmt"
	"strings"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fluxcd/pkg/runtime/conditions"

	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"

	apiv1alpha1 "github.com/openmcp-project/service-provider-metrics-operator/api/v1alpha1"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/resources"
)

const (
	// DefaultNamespace is the default namespace where Metrics Operator components are deployed on the ControlPlane
	DefaultNamespace = "metrics-operator"
	// OCIRepositoryName is the name of the Metrics Operator OCIRepository resource
	OCIRepositoryName = "metrics-operator"
	// HelmReleaseName is the name of the Metrics Operator HelmRelease resource
	HelmReleaseName = "metrics-operator"
)

// ManageFluxResourcesParams groups all parameters to create the required managed flux resources
type ManageFluxResourcesParams struct {
	// Cluster defines where the resources will be created
	Cluster resources.ManagedCluster
	// CPNamespace defines the namespace name that deploys Metrics Operator
	CPNamespace string
	// WorkloadNamespace defines the target namespace on the workload cluster where the chart is deployed
	WorkloadNamespace string
	// ChartPullSecretName defines the name of the secret copy that will be placed in the Cluster namespace
	ChartPullSecretName string
	// Obj is the tenant API object that is being reconciled
	Obj *apiv1alpha1.MetricsOperator
	// Interval defines OCIRepository and HelmRelease reconcile intervals
	Interval time.Duration
	// ClusterContext of the current reconciliation context
	ClusterContext clusteraccess.ClusterContext
	// RequestedVersion is the version of Metrics Operator that a user requested through the onboarding API
	RequestedVersion apiv1alpha1.MetricsOperatorVersion
}

// ManageFluxResources configures OCIRepo and HelmRelease
func ManageFluxResources(p ManageFluxResourcesParams) {
	ociRepo := resources.NewManagedObject(&sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      OCIRepositoryName,
			Namespace: p.Cluster.GetDefaultNamespace(),
		},
	}, resources.ManagedObjectContext{
		ReconcileFunc: func(_ context.Context, o client.Object) error {
			ociRepo, ok := o.(*sourcev1.OCIRepository)
			if !ok {
				return fmt.Errorf("expected *sourcev1.OCIRepository, got %T", o)
			}
			if p.RequestedVersion.ChartURL == nil {
				// this should never happen as long as defaulting works properly
				return fmt.Errorf("missing ChartURL definition for Flux version %s", p.RequestedVersion.Version)
			}
			ociRepo.Spec = sourcev1.OCIRepositorySpec{
				Interval: &metav1.Duration{Duration: p.Interval},
				URL:      *p.RequestedVersion.ChartURL,
				Insecure: strings.Contains(*p.RequestedVersion.ChartURL, "local") || strings.Contains(*p.RequestedVersion.ChartURL, "127.0.0.1"),
				Reference: &sourcev1.OCIRepositoryRef{
					Tag: p.RequestedVersion.ChartVersion,
				},
				// required to always select the correct OCI layer
				// this mitigates non-deterministic layer ordering across different metrics operator versions
				// that prevented the OCIRepository from getting ready for some metrics operator versions
				// https://fluxcd.io/flux/components/source/ocirepositories/#layer-selector
				LayerSelector: &sourcev1.OCILayerSelector{
					MediaType: "application/vnd.cncf.helm.chart.content.v1.tar+gzip",
					Operation: "extract",
				},
			}
			if p.ChartPullSecretName != "" {
				ociRepo.Spec.SecretRef = &meta.LocalObjectReference{
					Name: p.ChartPullSecretName,
				}
			}
			return nil
		},
		DependsOn:      []resources.ManagedObject{},
		DeletionPolicy: resources.Delete,
		StatusFunc:     FluxStatus,
	})
	p.Cluster.AddObject(ociRepo)

	workloadHelmRelease := resources.NewManagedObject(&helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      HelmReleaseName,
			Namespace: p.Cluster.GetDefaultNamespace(),
		},
	}, resources.ManagedObjectContext{
		ReconcileFunc: func(_ context.Context, o client.Object) error {
			helmRelease, ok := o.(*helmv2.HelmRelease)
			if !ok {
				return fmt.Errorf("expected *helmv2.HelmRelease, got %T", o)
			}
			helmRelease.Spec = helmv2.HelmReleaseSpec{
				Interval: metav1.Duration{Duration: p.Interval},
				ChartRef: &helmv2.CrossNamespaceSourceReference{
					Kind:      "OCIRepository",
					Name:      OCIRepositoryName,
					Namespace: p.Cluster.GetDefaultNamespace(),
				},
				KubeConfig: &meta.KubeConfigReference{
					SecretRef: &meta.SecretKeyReference{
						Name: p.ClusterContext.WorkloadAccessSecretKey.Name,
						Key:  "kubeconfig",
					},
				},
				Install: &helmv2.Install{
					Remediation: &helmv2.InstallRemediation{
						Retries: 3,
					},
					CreateNamespace: true,
				},
				DriftDetection: &helmv2.DriftDetection{
					Mode: helmv2.DriftDetectionEnabled,
				},
				Values:           p.RequestedVersion.HelmValues,
				TargetNamespace:  p.WorkloadNamespace,
				StorageNamespace: p.WorkloadNamespace,
			}
			return nil
		},
		DependsOn:      []resources.ManagedObject{ociRepo},
		DeletionPolicy: resources.Delete,
		StatusFunc:     HelmReleaseStatus(ociRepo),
	})
	p.Cluster.AddObject(workloadHelmRelease)

}

// FluxStatus indicates whether the given object is in phase terminating, pending, failed or ready, and
// whether Flux is still actively working on the current generation. Flux stamps the generation it
// reconciled on each condition. Until the Ready condition carries the current generation, it belongs to an
// older spec, so the object is pending. An object that Flux has stopped retrying (Stalled=True) is failed.
// Working is true while Flux hasn't reached a verdict on the current generation: no Ready condition, a stale
// observedGeneration, or Ready=Unknown (helm-controller and source-controller set Unknown while they run an
// action). Ready=False for the current generation is a failure, so readinessResult backs off for it.
func FluxStatus(o client.Object, rl apiv1alpha1.ResourceLocation) resources.Status {
	fluxObject := o.(conditions.Getter)
	if !o.GetDeletionTimestamp().IsZero() {
		return resources.Status{
			Phase:    apiv1alpha1.Terminating,
			Message:  "Resource is terminating.",
			Location: rl,
		}
	}
	ready := conditions.Get(fluxObject, meta.ReadyCondition)
	if ready != nil && ready.ObservedGeneration != o.GetGeneration() {
		// The Ready condition belongs to an older spec, so Flux still has to catch up to the current one.
		return resources.Status{
			Phase:    apiv1alpha1.Pending,
			Message:  "Waiting for Flux to reconcile the latest changes",
			Location: rl,
			Working:  true,
		}
	}
	if conditions.IsTrue(fluxObject, meta.ReadyCondition) {
		return resources.Status{
			Phase:    apiv1alpha1.Ready,
			Message:  "Resource is ready",
			Location: rl,
		}
	}
	if conditions.IsTrue(fluxObject, meta.StalledCondition) {
		return resources.Status{
			Phase:    apiv1alpha1.Failed,
			Message:  conditions.GetMessage(fluxObject, meta.StalledCondition),
			Location: rl,
		}
	}
	// No Ready condition yet, or Ready=False or Unknown for the current generation, not stalled. Only a
	// missing Ready or Ready=Unknown means Flux is busy. Reconciling=True can't tell busy from failed: Flux
	// keeps it after a failed reconcile until one succeeds.
	working := ready == nil || ready.Status == metav1.ConditionUnknown
	return resources.Status{
		Phase:    apiv1alpha1.Pending,
		Message:  "Resource is not ready",
		Location: rl,
		Working:  working,
	}
}

// HelmReleaseStatus returns the StatusFunc for a HelmRelease that installs the chart of the given
// OCIRepository. The chart version is set on the OCIRepository, so a version change doesn't change the
// HelmRelease's generation, and its Ready or Stalled condition can still belong to the previous chart.
// helm-controller records the artifact revision it last attempted; until that refers to the
// OCIRepository's current artifact, the HelmRelease is pending, and Flux's own Ready message, if any, is
// kept in the status message. Without a current artifact there is nothing to catch up to, so the
// HelmRelease's own status is kept.
func HelmReleaseStatus(ociRepo resources.ManagedObject) resources.StatusFunc {
	return func(o client.Object, rl apiv1alpha1.ResourceLocation) resources.Status {
		status := FluxStatus(o, rl)
		if status.Phase != apiv1alpha1.Ready && status.Phase != apiv1alpha1.Failed {
			// Pending: FluxStatus already set Working from the HelmRelease's own conditions.
			return status
		}
		hr, ok := o.(*helmv2.HelmRelease)
		repo, repoOK := ociRepo.GetObject().(*sourcev1.OCIRepository)
		if !ok || !repoOK || appliedCurrentChart(hr, repo) {
			// The Ready or Failed verdict belongs to the current chart, so Flux isn't working on it.
			return status
		}
		// The verdict belongs to an older chart; Flux still has to apply the current one, so it is working.
		message := "Waiting for Flux to apply the current chart"
		if ready := conditions.Get(hr, meta.ReadyCondition); ready != nil && ready.Status == metav1.ConditionFalse && ready.Message != "" {
			message += ": " + ready.Message
		}
		return resources.Status{
			Phase:    apiv1alpha1.Pending,
			Message:  message,
			Location: rl,
			Working:  true,
		}
	}
}

// appliedCurrentChart reports whether the HelmRelease's conditions belong to the OCIRepository's current artifact.
func appliedCurrentChart(hr *helmv2.HelmRelease, repo *sourcev1.OCIRepository) bool {
	// An empty digest with Stalled=True is a stall before any attempt (e.g. an invalid CEL expression), which belongs to the current spec.
	if hr.Status.LastAttemptedRevisionDigest == "" && conditions.IsStalled(hr) {
		return true
	}
	return repo.Status.Artifact == nil || attemptedArtifact(hr.Status.LastAttemptedRevisionDigest, repo.Status.Artifact.Revision)
}

// attemptedArtifact reports whether a HelmRelease's lastAttemptedRevisionDigest refers to the OCIRepository
// artifact revision. helm-controller records only the digest part of "<tag>@<digest>" for a semver tag and the
// whole revision for any other tag (mutateChartWithSourceRevision).
func attemptedArtifact(lastAttemptedRevisionDigest, revision string) bool {
	return lastAttemptedRevisionDigest == revision || lastAttemptedRevisionDigest == artifactDigest(revision)
}

// artifactDigest returns the digest part of an OCIRepository artifact revision, which is either
// "<tag>@<digest>" or "<digest>".
func artifactDigest(revision string) string {
	if _, digest, found := strings.Cut(revision, "@"); found {
		return digest
	}
	return revision
}
