package flux

import (
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiv1alpha1 "github.com/openmcp-project/service-provider-metrics-operator/api/v1alpha1"
	"github.com/openmcp-project/service-provider-metrics-operator/pkg/metricsoperator/resources"
)

func TestFluxStatus(t *testing.T) {
	tests := []struct {
		name          string
		ociRepository bool
		generation    int64
		conditions    []metav1.Condition
		want          apiv1alpha1.InstancePhase
		wantWorking   bool
	}{
		{
			name:        "no conditions",
			want:        apiv1alpha1.Pending,
			wantWorking: true,
		},
		{
			name:       "ready",
			conditions: []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue}},
			want:       apiv1alpha1.Ready,
		},
		{
			// helm-controller's end state after a prerequisite failure: it marks Reconciling at the start of
			// the reconcile and doesn't remove it when it fails.
			name: "helm-controller failure keeps reconciling but is not working",
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "ValuesError", Message: "could not resolve values"},
				{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason, Message: "Fulfilling prerequisites"},
			},
			want: apiv1alpha1.Pending,
		},
		{
			// source-controller's end state after a failed fetch: Reconciling stays, reason ProgressingWithRetry.
			name:          "source-controller fetch failure keeps reconciling but is not working",
			ociRepository: true,
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: sourcev1.ReadOperationFailedReason, Message: "tag not found"},
				{Type: sourcev1.FetchFailedCondition, Status: metav1.ConditionTrue, Reason: sourcev1.ReadOperationFailedReason},
				{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingWithRetryReason},
			},
			want: apiv1alpha1.Pending,
		},
		{
			name: "ready unknown while an action runs is working",
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: meta.ProgressingReason, Message: "Running 'upgrade' action"},
				{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason},
			},
			want:        apiv1alpha1.Pending,
			wantWorking: true,
		},
		{
			name:        "ready unknown is working",
			conditions:  []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionUnknown}},
			want:        apiv1alpha1.Pending,
			wantWorking: true,
		},
		{
			name:        "ready for an older generation",
			generation:  2,
			conditions:  []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, ObservedGeneration: 1}},
			want:        apiv1alpha1.Pending,
			wantWorking: true,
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
			want:        apiv1alpha1.Pending,
			wantWorking: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var obj client.Object = &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{Name: HelmReleaseName, Generation: tt.generation},
				Status:     helmv2.HelmReleaseStatus{Conditions: tt.conditions},
			}
			if tt.ociRepository {
				obj = &sourcev1.OCIRepository{
					ObjectMeta: metav1.ObjectMeta{Name: OCIRepositoryName, Generation: tt.generation},
					Status:     sourcev1.OCIRepositoryStatus{Conditions: tt.conditions},
				}
			}
			status := FluxStatus(obj, apiv1alpha1.PlatformCluster)
			assert.Equal(t, tt.want, status.Phase)
			assert.Equal(t, tt.wantWorking, status.Working)
			assert.Equal(t, apiv1alpha1.PlatformCluster, status.Location)
		})
	}
}

func TestHelmReleaseStatus(t *testing.T) {
	const (
		currentRevision = "1.0.0@sha256:current"
		currentDigest   = "sha256:current"
		previousDigest  = "sha256:previous"
		latestRevision  = "latest@sha256:current"
		latestPrevious  = "latest@sha256:previous"
	)
	readyConditions := []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue}}
	stalledConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse},
		{Type: meta.StalledCondition, Status: metav1.ConditionTrue},
	}
	stalledWithMessage := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Message: "boom"},
		{Type: meta.StalledCondition, Status: metav1.ConditionTrue},
	}
	// The condition sets below are what helm-controller leaves on the HelmRelease. A failure without stalling
	// keeps Reconciling=True; only Ready tells busy (Unknown) from failed (False).
	installFailedConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "InstallFailed", Message: "boom"},
		{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingWithRetryReason},
	}
	upgradingConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: meta.ProgressingReason, Message: "Running 'upgrade' action"},
		{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason},
	}
	tests := []struct {
		name            string
		ociRevision     string
		conditions      []metav1.Condition
		hrDigest        string
		want            apiv1alpha1.InstancePhase
		wantWorking     bool
		messageContains string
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
			wantWorking: true,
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
			wantWorking: true,
		},
		{
			name:            "stalled on the previous chart keeps Flux's message",
			ociRevision:     currentRevision,
			conditions:      stalledWithMessage,
			hrDigest:        previousDigest,
			want:            apiv1alpha1.Pending,
			wantWorking:     true,
			messageContains: "boom",
		},
		{
			name:        "stalled before any attempt",
			ociRevision: currentRevision,
			conditions:  stalledWithMessage,
			want:        apiv1alpha1.Failed,
		},
		{
			name:        "ready for the current chart with a non-semver tag",
			ociRevision: latestRevision,
			conditions:  readyConditions,
			hrDigest:    latestRevision,
			want:        apiv1alpha1.Ready,
		},
		{
			name:        "ready for the previous chart with a non-semver tag",
			ociRevision: latestRevision,
			conditions:  readyConditions,
			hrDigest:    latestPrevious,
			want:        apiv1alpha1.Pending,
			wantWorking: true,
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
			wantWorking: true,
		},
		{
			// helm-controller after an install failure with retries left: Reconciling stays, but Flux isn't busy.
			name:        "install failed on the current chart is not working",
			ociRevision: currentRevision,
			conditions:  installFailedConditions,
			hrDigest:    currentDigest,
			want:        apiv1alpha1.Pending,
		},
		{
			name:        "upgrading the current chart is working",
			ociRevision: currentRevision,
			conditions:  upgradingConditions,
			hrDigest:    currentDigest,
			want:        apiv1alpha1.Pending,
			wantWorking: true,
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
			assert.Equal(t, tt.wantWorking, status.Working)
			assert.Equal(t, apiv1alpha1.PlatformCluster, status.Location)
			assert.Contains(t, status.Message, tt.messageContains)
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

func TestAttemptedArtifact(t *testing.T) {
	tests := []struct {
		lastAttempted string
		revision      string
		want          bool
	}{
		{lastAttempted: "sha256:a", revision: "3.0.0@sha256:a", want: true},
		{lastAttempted: "latest@sha256:a", revision: "latest@sha256:a", want: true},
		{lastAttempted: "sha256:a", revision: "sha256:a", want: true},
		{lastAttempted: "sha256:b", revision: "latest@sha256:a", want: false},
		{lastAttempted: "sha256:b", revision: "3.0.0@sha256:a", want: false},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, attemptedArtifact(tt.lastAttempted, tt.revision), "lastAttempted %q, revision %q", tt.lastAttempted, tt.revision)
	}
}
