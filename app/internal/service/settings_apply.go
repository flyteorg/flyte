package service

import (
	"fmt"
	"strings"

	flyteapp "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/app"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/settings"
)

// checkAppPolicy rejects a spec that breaks a policy in the resolved settings. A policy
// overrides the request, so the app is not deployed with a changed spec that its owner
// did not ask for.
func checkAppPolicy(spec *flyteapp.Spec, resolved *settings.Settings) error {
	disallow := resolved.GetApp().GetDisallowAnonymous()
	if disallow.GetState() != settings.SettingState_SETTING_STATE_VALUE || !disallow.GetBoolValue() {
		return nil
	}
	if !spec.GetSecurityContext().GetAllowAnonymous() {
		return nil
	}
	scope := strings.ToLower(strings.TrimPrefix(disallow.GetScopeLevel().String(), "SCOPE_LEVEL_"))
	return fmt.Errorf("anonymous access to apps is disallowed by the app.disallow_anonymous setting (%s scope): "+
		"deploy the app with authentication required", scope)
}

// applyAppSettings fills spec fields the request left unset with values resolved from
// settings. A value in the request always wins, and settings win over the static app
// config defaults that the KService build applies later. This is the same order that
// applyRunSettings in the runs service uses for tasks.
func applyAppSettings(spec *flyteapp.Spec, resolved *settings.Settings) {
	applyServiceAccount(spec, resolved.GetSecurity().GetServiceAccount())
}

// applyServiceAccount fills only the service account and keeps the other security
// context fields.
func applyServiceAccount(spec *flyteapp.Spec, serviceAccount *settings.StringSetting) {
	if serviceAccount.GetState() != settings.SettingState_SETTING_STATE_VALUE || requestsServiceAccount(spec) {
		return
	}
	if spec.SecurityContext == nil {
		spec.SecurityContext = &flyteapp.SecurityContext{}
	}
	if spec.SecurityContext.RunAs == nil {
		spec.SecurityContext.RunAs = &core.Identity{}
	}
	spec.SecurityContext.RunAs.K8SServiceAccount = serviceAccount.GetStringValue()
}

// requestsServiceAccount reports whether the request names a service account, either in
// its security context or in the raw pod spec of a K8sPod payload.
func requestsServiceAccount(spec *flyteapp.Spec) bool {
	if spec.GetSecurityContext().GetRunAs().GetK8SServiceAccount() != "" {
		return true
	}
	podSpec := spec.GetPod().GetPodSpec().GetFields()
	return podSpec["serviceAccountName"].GetStringValue() != ""
}
