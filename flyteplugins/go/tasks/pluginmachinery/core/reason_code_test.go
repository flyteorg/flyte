package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReasonCode_String(t *testing.T) {
	assert.Equal(t, "unspecified", ReasonCodeUnspecified.String())
	assert.Equal(t, "namespace_quota", ReasonCodeNamespaceQuota.String())
	assert.Equal(t, "image_pull_error", ReasonCodeImagePullError.String())

	// A number nobody defined has one fixed name, whatever the number.
	assert.Equal(t, "unknown", ReasonCode(999).String())
	assert.Equal(t, "unknown", ReasonCode(-1).String())
	assert.Equal(t, "unknown", (ReasonCodePluginMin + 900001).String())
}

func TestReasonCode_Known(t *testing.T) {
	assert.False(t, ReasonCodeUnspecified.Known())
	assert.True(t, ReasonCodeUnschedulable.Known())
	assert.False(t, ReasonCode(999).Known())
}

// The numbers and names of the codes defined here are part of the API: consumers store the number
// and put the name on metrics. This test fails when one of them changes.
func TestReasonCodes_DefinedHereAreStable(t *testing.T) {
	want := map[ReasonCode]string{
		1: "namespace_quota",
		2: "previous_resource_terminating",
		3: "unschedulable",
		4: "scheduling_gated",
		5: "pod_initializing",
		6: "container_creating",
		7: "image_pull_error",
		8: "container_create_error",
		9: "container_config_error",
	}

	got := map[ReasonCode]string{}
	for _, code := range ReasonCodes() {
		if code < ReasonCodePluginMin {
			got[code] = code.String()
		}
	}
	assert.Equal(t, want, got)
}

func TestMustRegisterReasonCode(t *testing.T) {
	code := MustRegisterReasonCode(ReasonCodePluginMin+900100, "test_plugin_wait")

	assert.Equal(t, ReasonCodePluginMin+900100, code)
	assert.Equal(t, "test_plugin_wait", code.String())
	assert.True(t, code.Known())
	assert.Contains(t, ReasonCodes(), code)
	assert.IsIncreasing(t, ReasonCodes())
	assert.NotContains(t, ReasonCodes(), ReasonCodeUnspecified)
}

func TestMustRegisterReasonCode_Rejects(t *testing.T) {
	taken := MustRegisterReasonCode(ReasonCodePluginMin+900200, "test_taken")

	tests := []struct {
		name     string
		code     ReasonCode
		codeName string
	}{
		{"a number reserved for this repository", ReasonCodePluginMin - 1, "test_reserved_number"},
		{"the unspecified code", ReasonCodeUnspecified, "test_zero"},
		{"a number already registered", taken, "test_other_name"},
		{"a name already registered", ReasonCodePluginMin + 900201, "test_taken"},
		{"the name of a code defined here", ReasonCodePluginMin + 900202, "unschedulable"},
		{"the name kept for unregistered numbers", ReasonCodePluginMin + 900203, "unknown"},
		{"the name of the unspecified code", ReasonCodePluginMin + 900204, "unspecified"},
		{"an empty name", ReasonCodePluginMin + 900205, ""},
		{"free text as a name", ReasonCodePluginMin + 900206, "pod default/a1b2 is unschedulable"},
		{"a name that is too long", ReasonCodePluginMin + 900207, "a_name_that_goes_on_for_longer_than_the_sixty_three_characters_allowed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Panics(t, func() { MustRegisterReasonCode(tt.code, tt.codeName) })
			if tt.code != taken {
				assert.False(t, tt.code.Known())
			}
		})
	}
	assert.Equal(t, "test_taken", taken.String())
}
