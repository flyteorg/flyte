package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	flyteorgv1 "github.com/flyteorg/flyte/v2/executor/api/v1"
)

func TestEnsureTerminalLabels_ReleasesSecretCopies(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, flyteorgv1.AddToScheme(scheme))

	newAction := func(ended flyteorgv1.TaskActionConditionType) *flyteorgv1.TaskAction {
		return &flyteorgv1.TaskAction{
			ObjectMeta: metav1.ObjectMeta{Name: "action", Namespace: "project-domain", UID: "action-uid"},
			Status: flyteorgv1.TaskActionStatus{Conditions: []metav1.Condition{{
				Type: string(ended), Status: metav1.ConditionTrue, LastTransitionTime: metav1.Now(),
			}}},
		}
	}
	secretCopy := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "copy", Namespace: "project-domain",
		Labels: map[string]string{"app.flyte.org/copied-from-namespace": "flyte", "app.flyte.org/copied-from-name": "copy"},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: flyteorgv1.GroupVersion.String(), Kind: "TaskAction", Name: "action", UID: "action-uid",
		}},
	}}
	failDelete := interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return errors.New("apiserver unavailable")
		},
	}

	tests := []struct {
		name          string
		ended         flyteorgv1.TaskActionConditionType
		referenceMode bool
		funcs         interceptor.Funcs
		wantErr       string
		wantCopy      bool
		wantLabeled   bool
	}{
		{
			name:          "deletes the copies of a succeeded action",
			ended:         flyteorgv1.ConditionTypeSucceeded,
			referenceMode: true,
			wantLabeled:   true,
		},
		{
			name:          "deletes the copies of a failed action",
			ended:         flyteorgv1.ConditionTypeFailed,
			referenceMode: true,
			wantLabeled:   true,
		},
		{
			name:        "keeps them when not in Reference mode",
			ended:       flyteorgv1.ConditionTypeSucceeded,
			wantCopy:    true,
			wantLabeled: true,
		},
		{
			name:          "leaves the action unlabeled, to retry, when the release fails",
			ended:         flyteorgv1.ConditionTypeSucceeded,
			referenceMode: true,
			funcs:         failDelete,
			wantErr:       "apiserver unavailable",
			wantCopy:      true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			action := newAction(tt.ended)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(action, secretCopy.DeepCopy()).
				WithInterceptorFuncs(tt.funcs).Build()
			got := &flyteorgv1.TaskAction{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(action), got))
			r := &TaskActionReconciler{Client: c}
			if tt.referenceMode {
				r.SecretCopyReader = c
			}

			err := r.ensureTerminalLabels(ctx, got)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			copyErr := c.Get(ctx, client.ObjectKeyFromObject(secretCopy), &corev1.Secret{})
			require.True(t, copyErr == nil || apierrors.IsNotFound(copyErr), copyErr)
			assert.Equal(t, tt.wantCopy, copyErr == nil)
			assert.Equal(t, tt.wantLabeled, got.Labels[LabelTerminationStatus] == LabelValueTerminated)
		})
	}
}
