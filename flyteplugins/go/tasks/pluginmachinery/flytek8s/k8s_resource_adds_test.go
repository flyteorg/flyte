package flytek8s

import (
	"context"
	"os"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	v12 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	//propellerCfg "github.com/flyteorg/flyte/flytepropeller/pkg/controller/config"
	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
	"github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

func TestGetExecutionEnvVars(t *testing.T) {
	mock := mockTaskExecutionIdentifier{}
	tests := []struct {
		name            string
		expectedEnvVars int
		consoleURL      string
		expectedEnvVar  *v12.EnvVar
	}{
		{
			"no-console-url",
			13,
			"",
			nil,
		},
		{
			"with-console-url",
			14,
			"scheme://host/path",
			&v12.EnvVar{
				Name:  "FLYTE_EXECUTION_URL",
				Value: "scheme://host/path/projects/proj/domains/domain/executions/name/nodeId/unique-node-id/nodes",
			},
		},
		{
			"with-console-url-ending-in-single-slash",
			14,
			"scheme://host/path/",
			&v12.EnvVar{
				Name:  "FLYTE_EXECUTION_URL",
				Value: "scheme://host/path/projects/proj/domains/domain/executions/name/nodeId/unique-node-id/nodes",
			},
		},
		{
			"with-console-url-ending-in-multiple-slashes",
			14,
			"scheme://host/path////",
			&v12.EnvVar{
				Name:  "FLYTE_EXECUTION_URL",
				Value: "scheme://host/path/projects/proj/domains/domain/executions/name/nodeId/unique-node-id/nodes",
			},
		},
	}
	for _, tt := range tests {
		envVars := GetExecutionEnvVars(mock, tt.consoleURL)
		assert.Len(t, envVars, tt.expectedEnvVars)
		if tt.expectedEnvVar != nil {
			assert.Equal(t, tt.expectedEnvVar, &envVars[5])
		}
	}
}

func TestGetTolerationsForResources(t *testing.T) {
	var empty []v12.Toleration
	var emptyConfig map[v12.ResourceName][]v12.Toleration

	tolGPU := v12.Toleration{
		Key:      "flyte/gpu",
		Value:    "dedicated",
		Operator: v12.TolerationOpEqual,
		Effect:   v12.TaintEffectNoSchedule,
	}

	tolEphemeralStorage := v12.Toleration{
		Key:      "ephemeral-storage",
		Value:    "dedicated",
		Operator: v12.TolerationOpExists,
		Effect:   v12.TaintEffectNoSchedule,
	}

	type args struct {
		resources v12.ResourceRequirements
	}
	tests := []struct {
		name        string
		args        args
		setVal      map[v12.ResourceName][]v12.Toleration
		setDefaults []v12.Toleration
		want        []v12.Toleration
	}{
		{
			"no-tolerations-limits",
			args{
				v12.ResourceRequirements{
					Limits: v12.ResourceList{
						v12.ResourceCPU:              resource.MustParse("1024m"),
						v12.ResourceEphemeralStorage: resource.MustParse("100M"),
					},
				},
			},
			emptyConfig,
			nil,
			empty,
		},
		{
			"no-tolerations-req",
			args{
				v12.ResourceRequirements{
					Requests: v12.ResourceList{
						v12.ResourceCPU:              resource.MustParse("1024m"),
						v12.ResourceEphemeralStorage: resource.MustParse("100M"),
					},
				},
			},
			emptyConfig,
			nil,
			empty,
		},
		{
			"no-tolerations-both",
			args{
				v12.ResourceRequirements{
					Limits: v12.ResourceList{
						v12.ResourceCPU:              resource.MustParse("1024m"),
						v12.ResourceEphemeralStorage: resource.MustParse("100M"),
					},
					Requests: v12.ResourceList{
						v12.ResourceCPU:              resource.MustParse("1024m"),
						v12.ResourceEphemeralStorage: resource.MustParse("100M"),
					},
				},
			},
			emptyConfig,
			nil,
			empty,
		},
		{
			"tolerations-limits",
			args{
				v12.ResourceRequirements{
					Limits: v12.ResourceList{
						v12.ResourceCPU:              resource.MustParse("1024m"),
						v12.ResourceEphemeralStorage: resource.MustParse("100M"),
					},
				},
			},
			map[v12.ResourceName][]v12.Toleration{
				v12.ResourceEphemeralStorage: {tolEphemeralStorage},
				ResourceNvidiaGPU:            {tolGPU},
			},
			nil,
			[]v12.Toleration{tolEphemeralStorage},
		},
		{
			"tolerations-req",
			args{
				v12.ResourceRequirements{
					Requests: v12.ResourceList{
						v12.ResourceCPU:              resource.MustParse("1024m"),
						v12.ResourceEphemeralStorage: resource.MustParse("100M"),
					},
				},
			},
			map[v12.ResourceName][]v12.Toleration{
				v12.ResourceEphemeralStorage: {tolEphemeralStorage},
				ResourceNvidiaGPU:            {tolGPU},
			},
			nil,
			[]v12.Toleration{tolEphemeralStorage},
		},
		{
			"tolerations-both",
			args{
				v12.ResourceRequirements{
					Limits: v12.ResourceList{
						v12.ResourceCPU:              resource.MustParse("1024m"),
						v12.ResourceEphemeralStorage: resource.MustParse("100M"),
					},
					Requests: v12.ResourceList{
						v12.ResourceCPU:              resource.MustParse("1024m"),
						v12.ResourceEphemeralStorage: resource.MustParse("100M"),
					},
				},
			},
			map[v12.ResourceName][]v12.Toleration{
				v12.ResourceEphemeralStorage: {tolEphemeralStorage},
				ResourceNvidiaGPU:            {tolGPU},
			},
			nil,
			[]v12.Toleration{tolEphemeralStorage},
		},
		{
			"no-tolerations-both",
			args{
				v12.ResourceRequirements{
					Limits: v12.ResourceList{
						v12.ResourceCPU:              resource.MustParse("1024m"),
						v12.ResourceEphemeralStorage: resource.MustParse("100M"),
						ResourceNvidiaGPU:            resource.MustParse("1"),
					},
					Requests: v12.ResourceList{
						v12.ResourceCPU:              resource.MustParse("1024m"),
						v12.ResourceEphemeralStorage: resource.MustParse("100M"),
					},
				},
			},
			map[v12.ResourceName][]v12.Toleration{
				v12.ResourceEphemeralStorage: {tolEphemeralStorage},
				ResourceNvidiaGPU:            {tolGPU},
			},
			nil,
			[]v12.Toleration{tolEphemeralStorage, tolGPU},
		},
		{
			"default-tolerations",
			args{},
			nil,
			[]v12.Toleration{tolEphemeralStorage},
			[]v12.Toleration{tolEphemeralStorage},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{ResourceTolerations: tt.setVal, DefaultTolerations: tt.setDefaults}))
			if got := GetPodTolerations(true, tt.args.resources); len(got) != len(tt.want) {
				t.Errorf("GetPodTolerations() = %v, want %v", got, tt.want)
			} else {
				for _, tol := range tt.want {
					assert.Contains(t, got, tol)
				}
			}
		})
	}
}

var testTaskExecutionIdentifier = core.TaskExecutionIdentifier{
	TaskId: &core.Identifier{
		ResourceType: core.ResourceType_TASK,
		Project:      "proj",
		Domain:       "domain",
		Name:         "name",
	},
	RetryAttempt: 1,
	NodeExecutionId: &core.NodeExecutionIdentifier{
		NodeId: "nodeId",
		ExecutionId: &core.WorkflowExecutionIdentifier{
			Project: "proj",
			Domain:  "domain",
			Name:    "name",
		},
	},
}

type mockTaskExecutionIdentifier struct{}

func (m mockTaskExecutionIdentifier) GetID() *core.TaskExecutionIdentifier {
	return &testTaskExecutionIdentifier
}

func (m mockTaskExecutionIdentifier) GetGeneratedNameWith(minLength, maxLength int) (string, error) {
	return "task-exec-name", nil
}

func (m mockTaskExecutionIdentifier) GetGeneratedName() string {
	return "task-exec-name"
}

func (m mockTaskExecutionIdentifier) GetUniqueNodeID() string {
	return "unique-node-id"
}

func TestDecorateEnvVars(t *testing.T) {
	ctx := context.Background()
	ctx = contextutils.WithWorkflowID(ctx, "fake_workflow")

	defaultEnv := []v12.EnvVar{
		{
			Name:  "x",
			Value: "y",
		},
	}
	additionalEnv := map[string]string{
		"k": "v",
	}
	var emptyEnvVar map[string]string
	envVarsFromEnv := map[string]string{
		"k": "value",
	}

	originalEnvVal := os.Getenv("value")
	err := os.Setenv("value", "v")
	if err != nil {
		t.Fatalf("failed to set env var 'value'; %v", err)
	}
	defer os.Setenv("value", originalEnvVal)

	expected := append(defaultEnv, GetContextEnvVars(ctx)...)
	expected = append(expected, GetExecutionEnvVars(mockTaskExecutionIdentifier{}, "")...)
	expectedOffloaded := append(expected, v12.EnvVar{Name: "_F_L_MIN_SIZE_MB", Value: "1"})
	expectedOffloaded = append(expectedOffloaded, v12.EnvVar{Name: "_F_L_MAX_SIZE_MB", Value: "42"})

	aggregated := append(expected, v12.EnvVar{Name: "k", Value: "v"})
	// A name present in the template and again in the execution metadata collapses to one entry:
	// the template's position, the execution metadata's value.
	collided := append([]v12.EnvVar{{Name: "x", Value: "y"}, {Name: "k", Value: "v"}}, GetContextEnvVars(ctx)...)
	collided = append(collided, GetExecutionEnvVars(mockTaskExecutionIdentifier{}, "")...)
	withinTemplate := append([]v12.EnvVar{{Name: "k", Value: "last"}}, GetContextEnvVars(ctx)...)
	withinTemplate = append(withinTemplate, GetExecutionEnvVars(mockTaskExecutionIdentifier{}, "")...)
	type args struct {
		envVars []v12.EnvVar
		id      pluginsCore.TaskExecutionID
	}
	tests := []struct {
		name                  string
		args                  args
		additionEnvVar        map[string]string
		additionEnvVarFromEnv map[string]string
		offloadingEnabled     bool
		offloadingEnvVar      map[string]string
		executionEnvVar       map[string]string
		consoleURL            string
		want                  []v12.EnvVar
	}{
		{
			"no-additional",
			args{envVars: defaultEnv, id: mockTaskExecutionIdentifier{}},
			emptyEnvVar,
			emptyEnvVar,
			false,
			emptyEnvVar,
			emptyEnvVar,
			"",
			expected,
		},
		// TODO @pvditt
		//{
		//	"no-additional-offloading-enabled",
		//	args{envVars: defaultEnv, id: mockTaskExecutionIdentifier{}},
		//	emptyEnvVar,
		//	emptyEnvVar,
		//	true,
		//	emptyEnvVar,
		//	emptyEnvVar,
		//	"",
		//	expectedOffloaded,
		//},
		{
			"with-additional",
			args{envVars: defaultEnv, id: mockTaskExecutionIdentifier{}},
			additionalEnv,
			emptyEnvVar,
			false,
			emptyEnvVar,
			emptyEnvVar,
			"",
			aggregated,
		},
		{
			"from-env",
			args{envVars: defaultEnv, id: mockTaskExecutionIdentifier{}},
			emptyEnvVar,
			envVarsFromEnv,
			false,
			emptyEnvVar,
			emptyEnvVar,
			"",
			aggregated,
		},
		{
			"from-execution-metadata",
			args{envVars: defaultEnv, id: mockTaskExecutionIdentifier{}},
			emptyEnvVar,
			emptyEnvVar,
			false,
			emptyEnvVar,
			additionalEnv,
			"",
			aggregated,
		},
		{
			// CRD-backed resources reject duplicate env names; the run-level value must win, as
			// kubelet would resolve it for a Pod.
			"template-and-execution-collision",
			args{envVars: []v12.EnvVar{{Name: "x", Value: "y"}, {Name: "k", Value: "template"}}, id: mockTaskExecutionIdentifier{}},
			emptyEnvVar,
			emptyEnvVar,
			false,
			emptyEnvVar,
			additionalEnv,
			"",
			collided,
		},
		{
			"duplicate-within-template",
			args{envVars: []v12.EnvVar{{Name: "k", Value: "first"}, {Name: "k", Value: "last"}}, id: mockTaskExecutionIdentifier{}},
			emptyEnvVar,
			emptyEnvVar,
			false,
			emptyEnvVar,
			emptyEnvVar,
			"",
			withinTemplate,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// TODO @pvditt
			//cfg := propellerCfg.GetConfig()
			//cfg.LiteralOffloadingConfig = propellerCfg.LiteralOffloadingConfig{
			//	Enabled:                  tt.offloadingEnabled,
			//	MinSizeInMBForOffloading: 1,
			//	MaxSizeInMBForOffloading: 42,
			//}

			assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
				DefaultEnvVars:        tt.additionEnvVar,
				DefaultEnvVarsFromEnv: tt.additionEnvVarFromEnv,
			}))
			if got, _ := DecorateEnvVars(ctx, tt.args.envVars, nil, tt.executionEnvVar, nil, tt.args.id, tt.consoleURL); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("DecorateEnvVars() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestDecorateEnvVars_SystemVarsWin verifies execution metadata env vars cannot override the
// env vars the system sets, while non-system keys still pass through.
func TestDecorateEnvVars_SystemVarsWin(t *testing.T) {
	ctx := contextutils.WithWorkflowID(context.Background(), "fake_workflow")
	assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{}))

	taskEnv := map[string]string{
		"FLYTE_INTERNAL_EXECUTION_PROJECT":  "hijacked",
		"FLYTE_ATTEMPT_NUMBER":              "99",
		"FLYTE_INTERNAL_EXECUTION_WORKFLOW": "hijacked",
		"LOG_LEVEL":                         "debug",
	}
	got, _ := DecorateEnvVars(ctx, nil, nil, taskEnv, nil, mockTaskExecutionIdentifier{}, "")

	values := make(map[string]string, len(got))
	for _, e := range got {
		values[e.Name] = e.Value
	}
	system := append(GetContextEnvVars(ctx), GetExecutionEnvVars(mockTaskExecutionIdentifier{}, "")...)
	for _, e := range system {
		assert.Equal(t, e.Value, values[e.Name], "system env var %s was overridden", e.Name)
	}
	assert.Equal(t, "debug", values["LOG_LEVEL"])
}

// TestDecorateEnvVars_Defaults verifies a default env var only fills a key nothing else sets, and that
// $(NAME) references, which resolve only to names defined earlier, work as if a set key had no default.
func TestDecorateEnvVars_Defaults(t *testing.T) {
	assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
		DefaultEnvVars: map[string]string{"PLATFORM": "$(DERIVED)"},
	}))
	t.Cleanup(func() { assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{})) })
	id := mockTaskExecutionIdentifier{}

	container := []v12.EnvVar{
		{Name: "BASE", Value: "task"},
		{Name: "FROM_SECRET", ValueFrom: &v12.EnvVarSource{SecretKeyRef: &v12.SecretKeySelector{Key: "k"}}},
		{Name: "EMPTY", Value: ""},
	}
	request := map[string]string{"DERIVED": "$(BASE)"}
	defaults := map[string]string{
		"BASE": "default", "FROM_SECRET": "default", "EMPTY": "default", "DERIVED": "default",
		"PLATFORM": "default", "FLYTE_ATTEMPT_NUMBER": "99", "LOG_DIR": "/logs/$(DERIVED)",
	}

	got, _ := DecorateEnvVars(context.Background(), container, nil, request, defaults, id, "")

	want := append([]v12.EnvVar{}, container...)
	want = append(want, GetExecutionEnvVars(id, "")...)
	want = append(want,
		v12.EnvVar{Name: "DERIVED", Value: "$(BASE)"},
		v12.EnvVar{Name: "PLATFORM", Value: "$(DERIVED)"},
		v12.EnvVar{Name: "LOG_DIR", Value: "/logs/$(DERIVED)"},
	)
	assert.Equal(t, want, got)
}

func TestGetPodTolerationsMIGPartitionResource(t *testing.T) {
	migMixedConfig(t, "nvidia.com/mig-{partition}")
	gpuTol := v12.Toleration{Key: "flyte/gpu", Value: "dedicated", Operator: v12.TolerationOpEqual, Effect: v12.TaintEffectNoSchedule}

	tols := GetPodTolerations(false, v12.ResourceRequirements{
		Limits: v12.ResourceList{"nvidia.com/mig-1g.5gb": resource.MustParse("1")},
	})
	assert.Equal(t, []v12.Toleration{gpuTol}, tols)

	// A resource that only looks like a partition of an unconfigured template gets nothing.
	tols = GetPodTolerations(false, v12.ResourceRequirements{
		Limits: v12.ResourceList{"amd.com/mig-1g.5gb": resource.MustParse("1")},
	})
	assert.Empty(t, tols)
}

func TestDecorateEnvVars_TelemetryOptOut(t *testing.T) {
	telemetryEnv := func(envVars []v12.EnvVar) []string {
		var got []string
		for _, e := range envVars {
			if e.Name == "DO_NOT_TRACK" {
				got = append(got, e.Value)
			}
		}
		return got
	}
	for _, name := range []string{"FLYTE_DISABLE_TELEMETRY", "DO_NOT_TRACK", "FLYTE_DISABLE_SENTRY"} {
		t.Setenv(name, "")
	}
	// The task's own env cannot re-enable telemetry the deployment turned off.
	taskEnv := map[string]string{"DO_NOT_TRACK": "0"}

	t.Run("enabled", func(t *testing.T) {
		envVars, _ := DecorateEnvVars(context.Background(), nil, nil, nil, nil, mockTaskExecutionIdentifier{}, "")
		assert.Empty(t, telemetryEnv(envVars))
	})
	t.Run("disabled", func(t *testing.T) {
		t.Setenv("DO_NOT_TRACK", "1")
		envVars, _ := DecorateEnvVars(context.Background(), nil, nil, taskEnv, nil, mockTaskExecutionIdentifier{}, "")
		assert.Equal(t, []string{"1"}, telemetryEnv(envVars))
	})
	t.Run("disabled-via-flyte-alias", func(t *testing.T) {
		t.Setenv("FLYTE_DISABLE_TELEMETRY", "true")
		envVars, _ := DecorateEnvVars(context.Background(), nil, nil, nil, nil, mockTaskExecutionIdentifier{}, "")
		assert.Equal(t, []string{"1"}, telemetryEnv(envVars))
	})
}
