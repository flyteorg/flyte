package controller

import (
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/util/yaml"

	flyteorgv1 "github.com/flyteorg/flyte/v2/executor/api/v1"
	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
)

func TestConditionMessage(t *testing.T) {
	atLimit := strings.Repeat("a", conditionMessageLimit)
	// "task " is 5 bytes and each euro sign is 3, so the cut falls inside a euro sign.
	multiByte := "task " + strings.Repeat("€", conditionMessageLimit)

	tests := []struct {
		name      string
		message   string
		wantCut   bool
		wantStart string
	}{
		{name: "empty message", message: ""},
		{name: "short message", message: "task failed"},
		{name: "message at the limit", message: atLimit},
		{name: "message one byte over the limit", message: atLimit + "b", wantCut: true, wantStart: "aaaa"},
		{name: "cut inside a multi-byte character", message: multiByte, wantCut: true, wantStart: "task €"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := conditionMessage(tt.message)
			assert.LessOrEqual(t, len(got), conditionMessageLimit)
			assert.True(t, utf8.ValidString(got))
			if !tt.wantCut {
				assert.Equal(t, tt.message, got)
				return
			}
			assert.True(t, strings.HasSuffix(got, truncatedSuffix))
			assert.True(t, strings.HasPrefix(got, tt.wantStart))
			assert.True(t, strings.HasPrefix(tt.message, strings.TrimSuffix(got, truncatedSuffix)))
		})
	}
}

func TestMapPhaseToConditionsCutsALongFailureMessage(t *testing.T) {
	message := strings.Repeat("x", 40_000)
	ta := &flyteorgv1.TaskAction{}

	mapPhaseToConditions(ta, pluginsCore.PhaseInfoFailure("USER:Error", message, nil))

	require.NotEmpty(t, ta.Status.Conditions)
	for _, cond := range ta.Status.Conditions {
		assert.LessOrEqual(t, len(cond.Message), conditionMessageLimit, "condition %s", cond.Type)
		assert.True(t, strings.HasSuffix(cond.Message, truncatedSuffix), "condition %s", cond.Type)
	}
	require.NotNil(t, ta.Status.ErrorState)
	assert.Equal(t, message, ta.Status.ErrorState.Message, "the ErrorState keeps the full message")
}

// TestConditionMessageLimitMatchesTheCRD fails when the maxLength of
// status.conditions[].message in the TaskAction CRD changes.
func TestConditionMessageLimitMatchesTheCRD(t *testing.T) {
	f, err := os.Open("../../config/crd/bases/flyte.org_taskactions.yaml")
	require.NoError(t, err)
	defer f.Close()

	var crd apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.NewYAMLOrJSONDecoder(f, 4096).Decode(&crd))

	for _, version := range crd.Spec.Versions {
		t.Run(version.Name, func(t *testing.T) {
			require.NotNil(t, version.Schema)
			message := version.Schema.OpenAPIV3Schema.
				Properties["status"].
				Properties["conditions"].
				Items.Schema.
				Properties["message"]
			require.NotNil(t, message.MaxLength)
			assert.Equal(t, int64(conditionMessageLimit), *message.MaxLength)
		})
	}
}
