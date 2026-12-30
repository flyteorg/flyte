package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	flyteapp "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/app"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/settings"
)

func serviceAccountSettings(state settings.SettingState, name string) *settings.Settings {
	return &settings.Settings{Security: &settings.SecuritySettings{
		ServiceAccount: &settings.StringSetting{State: state, StringValue: name},
	}}
}

func podAppSpec(t *testing.T, podSpec map[string]any) *flyteapp.Spec {
	t.Helper()
	s, err := structpb.NewStruct(podSpec)
	require.NoError(t, err)
	return &flyteapp.Spec{AppPayload: &flyteapp.Spec_Pod{Pod: &core.K8SPod{PodSpec: s}}}
}

func TestApplyAppSettings_ServiceAccount(t *testing.T) {
	settingsSA := serviceAccountSettings(settings.SettingState_SETTING_STATE_VALUE, "settings-sa")

	tests := []struct {
		name     string
		spec     *flyteapp.Spec
		resolved *settings.Settings
		want     string
	}{
		{
			name:     "fills an unset service account",
			spec:     &flyteapp.Spec{},
			resolved: settingsSA,
			want:     "settings-sa",
		},
		{
			name: "request wins",
			spec: &flyteapp.Spec{SecurityContext: &flyteapp.SecurityContext{
				RunAs: &core.Identity{K8SServiceAccount: "user-sa"},
			}},
			resolved: settingsSA,
			want:     "user-sa",
		},
		{
			name:     "inherit contributes nothing",
			spec:     &flyteapp.Spec{},
			resolved: serviceAccountSettings(settings.SettingState_SETTING_STATE_INHERIT, "settings-sa"),
			want:     "",
		},
		{
			name:     "no settings",
			spec:     &flyteapp.Spec{},
			resolved: nil,
			want:     "",
		},
		{
			name:     "unset contributes nothing",
			spec:     &flyteapp.Spec{},
			resolved: serviceAccountSettings(settings.SettingState_SETTING_STATE_UNSET, "settings-sa"),
			want:     "",
		},
		{
			name:     "pod spec that names a service account wins",
			spec:     podAppSpec(t, map[string]any{"serviceAccountName": "pod-sa"}),
			resolved: settingsSA,
			want:     "",
		},
		{
			name:     "fills a pod spec that names no service account",
			spec:     podAppSpec(t, map[string]any{}),
			resolved: settingsSA,
			want:     "settings-sa",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			applyAppSettings(tt.spec, tt.resolved)
			assert.Equal(t, tt.want, tt.spec.GetSecurityContext().GetRunAs().GetK8SServiceAccount())
		})
	}
}

func TestApplyAppSettings_KeepsOtherSecurityFields(t *testing.T) {
	spec := &flyteapp.Spec{SecurityContext: &flyteapp.SecurityContext{
		RunAs:   &core.Identity{IamRole: "role"},
		Secrets: []*core.Secret{{Key: "token"}},
	}}

	applyAppSettings(spec, serviceAccountSettings(settings.SettingState_SETTING_STATE_VALUE, "settings-sa"))

	assert.Equal(t, "settings-sa", spec.GetSecurityContext().GetRunAs().GetK8SServiceAccount())
	assert.Equal(t, "role", spec.GetSecurityContext().GetRunAs().GetIamRole())
	require.Len(t, spec.GetSecurityContext().GetSecrets(), 1)
	assert.Equal(t, "token", spec.GetSecurityContext().GetSecrets()[0].GetKey())
}

func disallowAnonymousSettings(state settings.SettingState, value bool) *settings.Settings {
	return &settings.Settings{App: &settings.AppSettings{
		DisallowAnonymous: &settings.BoolSetting{
			State: state, BoolValue: value, ScopeLevel: settings.ScopeLevel_SCOPE_LEVEL_DOMAIN,
		},
	}}
}

func TestCheckAppPolicy_DisallowAnonymous(t *testing.T) {
	anonymous := &flyteapp.Spec{SecurityContext: &flyteapp.SecurityContext{AllowAnonymous: true}}
	disallowed := disallowAnonymousSettings(settings.SettingState_SETTING_STATE_VALUE, true)

	tests := []struct {
		name     string
		spec     *flyteapp.Spec
		resolved *settings.Settings
		wantErr  bool
	}{
		{name: "anonymous app is rejected", spec: anonymous, resolved: disallowed, wantErr: true},
		{name: "authenticated app is allowed", spec: &flyteapp.Spec{}, resolved: disallowed},
		{
			name:     "false allows anonymous apps",
			spec:     anonymous,
			resolved: disallowAnonymousSettings(settings.SettingState_SETTING_STATE_VALUE, false),
		},
		{
			name:     "a value that is not set is ignored",
			spec:     anonymous,
			resolved: disallowAnonymousSettings(settings.SettingState_SETTING_STATE_UNSET, true),
		},
		{name: "no settings", spec: anonymous},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkAppPolicy(tt.spec, tt.resolved)
			if !tt.wantErr {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, "app.disallow_anonymous setting (domain scope)")
		})
	}
}
