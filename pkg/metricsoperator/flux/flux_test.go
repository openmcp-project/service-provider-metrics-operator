package flux

import (
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1alpha1 "github.com/openmcp-project/service-provider-metrics-operator/api/v1alpha1"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/resources"
)

func TestFluxStatus(t *testing.T) {
	tests := []struct {
		name       string
		generation int64
		conditions []metav1.Condition
		want       apiv1alpha1.InstancePhase
	}{
		{
			name: "no conditions",
			want: apiv1alpha1.Pending,
		},
		{
			name:       "ready",
			conditions: []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue}},
			want:       apiv1alpha1.Ready,
		},
		{
			name:       "not ready",
			conditions: []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionFalse}},
			want:       apiv1alpha1.Pending,
		},
		{
			name:       "ready for an older generation",
			generation: 2,
			conditions: []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, ObservedGeneration: 1}},
			want:       apiv1alpha1.Pending,
		},
		{
			name: "stalled",
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse},
				{Type: meta.StalledCondition, Status: metav1.ConditionTrue},
			},
			want: apiv1alpha1.Failed,
		},
		{
			name:       "stalled for an older generation",
			generation: 2,
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, ObservedGeneration: 1},
				{Type: meta.StalledCondition, Status: metav1.ConditionTrue, ObservedGeneration: 1},
			},
			want: apiv1alpha1.Pending,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hr := &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{Name: HelmReleaseName, Generation: tt.generation},
				Status:     helmv2.HelmReleaseStatus{Conditions: tt.conditions},
			}
			status := FluxStatus(hr, apiv1alpha1.PlatformCluster)
			assert.Equal(t, tt.want, status.Phase)
			assert.Equal(t, apiv1alpha1.PlatformCluster, status.Location)
		})
	}
}

func TestHelmReleaseStatus(t *testing.T) {
	const (
		currentRevision = "1.0.0@sha256:current"
		currentDigest   = "sha256:current"
		previousDigest  = "sha256:previous"
	)
	readyConditions := []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue}}
	stalledConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse},
		{Type: meta.StalledCondition, Status: metav1.ConditionTrue},
	}
	tests := []struct {
		name        string
		ociRevision string
		conditions  []metav1.Condition
		hrDigest    string
		want        apiv1alpha1.InstancePhase
	}{
		{
			name:        "ready for the current chart",
			ociRevision: currentRevision,
			conditions:  readyConditions,
			hrDigest:    currentDigest,
			want:        apiv1alpha1.Ready,
		},
		{
			name:        "ready for the previous chart",
			ociRevision: currentRevision,
			conditions:  readyConditions,
			hrDigest:    previousDigest,
			want:        apiv1alpha1.Pending,
		},
		{
			name:        "stalled on the current chart",
			ociRevision: currentRevision,
			conditions:  stalledConditions,
			hrDigest:    currentDigest,
			want:        apiv1alpha1.Failed,
		},
		{
			name:        "stalled on the previous chart",
			ociRevision: currentRevision,
			conditions:  stalledConditions,
			hrDigest:    previousDigest,
			want:        apiv1alpha1.Pending,
		},
		{
			name:       "stalled without an OCIRepository artifact",
			conditions: stalledConditions,
			hrDigest:   previousDigest,
			want:       apiv1alpha1.Failed,
		},
		{
			name:        "not ready",
			ociRevision: currentRevision,
			hrDigest:    previousDigest,
			want:        apiv1alpha1.Pending,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &sourcev1.OCIRepository{ObjectMeta: metav1.ObjectMeta{Name: OCIRepositoryName}}
			if tt.ociRevision != "" {
				repo.Status.Artifact = &meta.Artifact{Revision: tt.ociRevision}
			}
			hr := &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{Name: HelmReleaseName},
				Status:     helmv2.HelmReleaseStatus{Conditions: tt.conditions, LastAttemptedRevisionDigest: tt.hrDigest},
			}
			status := HelmReleaseStatus(resources.NewManagedObject(repo, resources.ManagedObjectContext{}))(hr, apiv1alpha1.PlatformCluster)
			assert.Equal(t, tt.want, status.Phase)
			assert.Equal(t, apiv1alpha1.PlatformCluster, status.Location)
		})
	}
}

func TestManageFluxResources_HelmReleaseFollowsOCIRepositoryArtifact(t *testing.T) {
	cluster := resources.NewManagedCluster(nil, nil, "tenant", resources.PlatformCluster)
	ManageFluxResources(ManageFluxResourcesParams{Cluster: cluster})
	objects := cluster.GetObjects()
	require.Len(t, objects, 2)
	repo, ok := objects[0].GetObject().(*sourcev1.OCIRepository)
	require.True(t, ok)
	hr, ok := objects[1].GetObject().(*helmv2.HelmRelease)
	require.True(t, ok)

	// The HelmRelease is ready for the previous chart, the OCIRepository already has the new one.
	repo.Status.Artifact = &meta.Artifact{Revision: "1.0.0@sha256:current"}
	hr.Status.Conditions = []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue}}
	hr.Status.LastAttemptedRevisionDigest = "sha256:previous"
	assert.Equal(t, apiv1alpha1.Pending, objects[1].GetStatus(apiv1alpha1.PlatformCluster).Phase)
}

func TestArtifactDigest(t *testing.T) {
	assert.Equal(t, "sha256:abc", artifactDigest("0.1.0@sha256:abc"))
	assert.Equal(t, "sha256:abc", artifactDigest("sha256:abc"))
}
