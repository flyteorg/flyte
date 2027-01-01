package flytek8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	pluginsCoreMock "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core/mocks"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/io"
	pluginsIOMock "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/io/mocks"
	config1 "github.com/flyteorg/flyte/v2/flytestdlib/config"
	"github.com/flyteorg/flyte/v2/flytestdlib/config/viper"
	"github.com/flyteorg/flyte/v2/flytestdlib/storage"
	"github.com/flyteorg/flyte/v2/flytestdlib/utils"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

func dummyTaskExecutionMetadata(resources *v1.ResourceRequirements, extendedResources *core.ExtendedResources, containerImage string, podTemplate *core.K8SPod) pluginsCore.TaskExecutionMetadata {
	taskExecutionMetadata := &pluginsCoreMock.TaskExecutionMetadata{}
	taskExecutionMetadata.EXPECT().GetNamespace().Return("test-namespace")
	taskExecutionMetadata.EXPECT().GetAnnotations().Return(map[string]string{"annotation-1": "val1"})
	taskExecutionMetadata.EXPECT().GetLabels().Return(map[string]string{"label-1": "val1"})
	taskExecutionMetadata.EXPECT().GetOwnerReference().Return(metav1.OwnerReference{
		Kind: "node",
		Name: "blah",
	})
	taskExecutionMetadata.EXPECT().GetK8sServiceAccount().Return("service-account")
	tID := &pluginsCoreMock.TaskExecutionID{}
	tID.EXPECT().GetID().Return(&core.TaskExecutionIdentifier{
		NodeExecutionId: &core.NodeExecutionIdentifier{
			ExecutionId: &core.WorkflowExecutionIdentifier{
				Name:    "my_name",
				Project: "my_project",
				Domain:  "my_domain",
			},
		},
	})
	tID.EXPECT().GetGeneratedName().Return("some-acceptable-name")
	taskExecutionMetadata.EXPECT().GetTaskExecutionID().Return(tID)

	to := &pluginsCoreMock.TaskOverrides{}
	to.EXPECT().GetResources().Return(resources)
	to.EXPECT().GetExtendedResources().Return(extendedResources)
	to.EXPECT().GetContainerImage().Return(containerImage)
	to.EXPECT().GetPodTemplate().Return(podTemplate)
	taskExecutionMetadata.EXPECT().GetOverrides().Return(to)
	taskExecutionMetadata.EXPECT().IsInterruptible().Return(true)
	taskExecutionMetadata.EXPECT().GetPlatformResources().Return(&v1.ResourceRequirements{})
	taskExecutionMetadata.EXPECT().GetEnvironmentVariables().Return(nil)
	taskExecutionMetadata.EXPECT().GetConsoleURL().Return("")
	return taskExecutionMetadata
}

func dummyTaskTemplate() *core.TaskTemplate {
	return &core.TaskTemplate{
		Type: "test",
		Target: &core.TaskTemplate_Container{
			Container: &core.Container{
				Command: []string{"command"},
				Args:    []string{"{{.Input}}"},
			},
		},
	}
}

func dummyInputReader() io.InputReader {
	inputReader := &pluginsIOMock.InputReader{}
	inputReader.EXPECT().GetInputPath().Return(storage.DataReference("test-data-reference"))
	inputReader.EXPECT().GetInputPrefixPath().Return(storage.DataReference("test-data-reference-prefix"))
	inputReader.EXPECT().Get(mock.Anything).Return(&core.LiteralMap{}, nil)
	return inputReader
}

func dummyExecContext(taskTemplate *core.TaskTemplate, r *v1.ResourceRequirements, rm *core.ExtendedResources, containerImage string, podTemplate *core.K8SPod) pluginsCore.TaskExecutionContext {
	ow := &pluginsIOMock.OutputWriter{}
	ow.EXPECT().GetOutputPrefixPath().Return("")
	ow.EXPECT().GetRawOutputPrefix().Return("")
	ow.EXPECT().GetCheckpointPrefix().Return("/checkpoint")
	ow.EXPECT().GetPreviousCheckpointsPrefix().Return("/prev")

	tCtx := &pluginsCoreMock.TaskExecutionContext{}
	tCtx.EXPECT().TaskExecutionMetadata().Return(dummyTaskExecutionMetadata(r, rm, containerImage, podTemplate))
	tCtx.EXPECT().InputReader().Return(dummyInputReader())
	tCtx.EXPECT().OutputWriter().Return(ow)

	taskReader := &pluginsCoreMock.TaskReader{}
	taskReader.EXPECT().Read(mock.Anything).Return(taskTemplate, nil)
	tCtx.EXPECT().TaskReader().Return(taskReader)
	return tCtx
}

func TestPodSetup(t *testing.T) {
	configAccessor := viper.NewAccessor(config1.Options{
		StrictMode:  true,
		SearchPaths: []string{"testdata/config.yaml"},
	})
	err := configAccessor.UpdateConfig(context.TODO())
	assert.NoError(t, err)

	t.Run("ApplyInterruptibleNodeAffinity", TestApplyInterruptibleNodeAffinity)
	t.Run("UpdatePod", updatePod)
	t.Run("ToK8sPodInterruptible", toK8sPodInterruptible)
}

func TestAddRequiredNodeSelectorRequirements(t *testing.T) {
	t.Run("with empty node affinity", func(t *testing.T) {
		affinity := v1.Affinity{}
		nst := v1.NodeSelectorRequirement{
			Key:      "new",
			Operator: v1.NodeSelectorOpIn,
			Values:   []string{"new"},
		}
		// Applying the same requirement twice must not duplicate it (callers like
		// ApplyGPUNodeSelectors may run more than once on the same pod spec).
		AddRequiredNodeSelectorRequirements(&affinity, nst)
		AddRequiredNodeSelectorRequirements(&affinity, nst)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "new",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"new"},
						},
					},
				},
			},
			affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
	})

	t.Run("with existing node affinity", func(t *testing.T) {
		affinity := v1.Affinity{
			NodeAffinity: &v1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{
					NodeSelectorTerms: []v1.NodeSelectorTerm{
						{
							MatchExpressions: []v1.NodeSelectorRequirement{
								{
									Key:      "required",
									Operator: v1.NodeSelectorOpIn,
									Values:   []string{"required"},
								},
							},
						},
					},
				},
				PreferredDuringSchedulingIgnoredDuringExecution: []v1.PreferredSchedulingTerm{
					{
						Weight: 1,
						Preference: v1.NodeSelectorTerm{
							MatchExpressions: []v1.NodeSelectorRequirement{
								{
									Key:      "preferred",
									Operator: v1.NodeSelectorOpIn,
									Values:   []string{"preferred"},
								},
							},
						},
					},
				},
			},
		}
		nst := v1.NodeSelectorRequirement{
			Key:      "new",
			Operator: v1.NodeSelectorOpIn,
			Values:   []string{"new"},
		}
		AddRequiredNodeSelectorRequirements(&affinity, nst)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "required",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"required"},
						},
						{
							Key:      "new",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"new"},
						},
					},
				},
			},
			affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
		assert.EqualValues(
			t,
			[]v1.PreferredSchedulingTerm{
				{
					Weight: 1,
					Preference: v1.NodeSelectorTerm{
						MatchExpressions: []v1.NodeSelectorRequirement{
							{
								Key:      "preferred",
								Operator: v1.NodeSelectorOpIn,
								Values:   []string{"preferred"},
							},
						},
					},
				},
			},
			affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution,
		)
	})
}

func TestAddPreferredNodeSelectorRequirements(t *testing.T) {
	t.Run("with empty node affinity", func(t *testing.T) {
		affinity := v1.Affinity{}
		nst := v1.NodeSelectorRequirement{
			Key:      "new",
			Operator: v1.NodeSelectorOpIn,
			Values:   []string{"new"},
		}
		AddPreferredNodeSelectorRequirements(&affinity, 10, nst)
		assert.EqualValues(
			t,
			[]v1.PreferredSchedulingTerm{
				{
					Weight: 10,
					Preference: v1.NodeSelectorTerm{
						MatchExpressions: []v1.NodeSelectorRequirement{
							{
								Key:      "new",
								Operator: v1.NodeSelectorOpIn,
								Values:   []string{"new"},
							},
						},
					},
				},
			},
			affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution,
		)
	})

	t.Run("with existing node affinity", func(t *testing.T) {
		affinity := v1.Affinity{
			NodeAffinity: &v1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{
					NodeSelectorTerms: []v1.NodeSelectorTerm{
						{
							MatchExpressions: []v1.NodeSelectorRequirement{
								{
									Key:      "required",
									Operator: v1.NodeSelectorOpIn,
									Values:   []string{"required"},
								},
							},
						},
					},
				},
				PreferredDuringSchedulingIgnoredDuringExecution: []v1.PreferredSchedulingTerm{
					{
						Weight: 1,
						Preference: v1.NodeSelectorTerm{
							MatchExpressions: []v1.NodeSelectorRequirement{
								{
									Key:      "preferred",
									Operator: v1.NodeSelectorOpIn,
									Values:   []string{"preferred"},
								},
							},
						},
					},
				},
			},
		}
		nst := v1.NodeSelectorRequirement{
			Key:      "new",
			Operator: v1.NodeSelectorOpIn,
			Values:   []string{"new"},
		}
		AddPreferredNodeSelectorRequirements(&affinity, 10, nst)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "required",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"required"},
						},
					},
				},
			},
			affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
		assert.EqualValues(
			t,
			[]v1.PreferredSchedulingTerm{
				{
					Weight: 1,
					Preference: v1.NodeSelectorTerm{
						MatchExpressions: []v1.NodeSelectorRequirement{
							{
								Key:      "preferred",
								Operator: v1.NodeSelectorOpIn,
								Values:   []string{"preferred"},
							},
						},
					},
				},
				{
					Weight: 10,
					Preference: v1.NodeSelectorTerm{
						MatchExpressions: []v1.NodeSelectorRequirement{
							{
								Key:      "new",
								Operator: v1.NodeSelectorOpIn,
								Values:   []string{"new"},
							},
						},
					},
				},
			},
			affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution,
		)
	})
}

func TestApplyInterruptibleNodeAffinity(t *testing.T) {
	t.Run("WithInterruptibleNodeSelectorRequirement", func(t *testing.T) {
		podSpec := v1.PodSpec{}
		ApplyInterruptibleNodeAffinity(true, &podSpec)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "x/interruptible",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"true"},
						},
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
	})

	t.Run("WithNonInterruptibleNodeSelectorRequirement", func(t *testing.T) {
		podSpec := v1.PodSpec{}
		ApplyInterruptibleNodeAffinity(false, &podSpec)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "x/interruptible",
							Operator: v1.NodeSelectorOpDoesNotExist,
						},
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
	})

	t.Run("WithExistingAffinityWithInterruptibleNodeSelectorRequirement", func(t *testing.T) {
		podSpec := v1.PodSpec{
			Affinity: &v1.Affinity{
				NodeAffinity: &v1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{
						NodeSelectorTerms: []v1.NodeSelectorTerm{
							{
								MatchExpressions: []v1.NodeSelectorRequirement{
									{
										Key:      "node selector requirement",
										Operator: v1.NodeSelectorOpIn,
										Values:   []string{"exists"},
									},
								},
							},
						},
					},
				},
			},
		}
		ApplyInterruptibleNodeAffinity(true, &podSpec)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "node selector requirement",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"exists"},
						},
						{
							Key:      "x/interruptible",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"true"},
						},
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
	})
}

func TestApplyExtendedResourcesOverrides(t *testing.T) {
	t4 := &core.ExtendedResources{
		GpuAccelerator: &core.GPUAccelerator{
			Device: "nvidia-tesla-t4",
		},
	}
	partitionedA100 := &core.ExtendedResources{
		GpuAccelerator: &core.GPUAccelerator{
			Device: "nvidia-tesla-a100",
			PartitionSizeValue: &core.GPUAccelerator_PartitionSize{
				PartitionSize: "1g.5gb",
			},
		},
	}
	unpartitionedA100 := &core.ExtendedResources{
		GpuAccelerator: &core.GPUAccelerator{
			Device: "nvidia-tesla-a100",
			PartitionSizeValue: &core.GPUAccelerator_Unpartitioned{
				Unpartitioned: true,
			},
		},
	}

	t.Run("base and overrides are nil", func(t *testing.T) {
		final := ApplyExtendedResourcesOverrides(nil, nil)
		assert.NotNil(t, final)
	})

	t.Run("base is nil", func(t *testing.T) {
		final := ApplyExtendedResourcesOverrides(nil, t4)
		assert.EqualValues(
			t,
			t4.GetGpuAccelerator(),
			final.GetGpuAccelerator(),
		)
	})

	t.Run("overrides is nil", func(t *testing.T) {
		final := ApplyExtendedResourcesOverrides(t4, nil)
		assert.EqualValues(
			t,
			t4.GetGpuAccelerator(),
			final.GetGpuAccelerator(),
		)
	})

	t.Run("merging", func(t *testing.T) {
		final := ApplyExtendedResourcesOverrides(partitionedA100, unpartitionedA100)
		assert.EqualValues(
			t,
			unpartitionedA100.GetGpuAccelerator(),
			final.GetGpuAccelerator(),
		)
	})
}

func TestApplyGPUNodeSelectors(t *testing.T) {
	assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
		GpuResourceName:           "nvidia.com/gpu",
		GpuDeviceNodeLabel:        "gpu-device",
		GpuPartitionSizeNodeLabel: "gpu-partition-size",
	}))

	basePodSpec := &v1.PodSpec{
		Containers: []v1.Container{
			{
				Resources: v1.ResourceRequirements{
					Limits: v1.ResourceList{
						"nvidia.com/gpu": resource.MustParse("1"),
					},
				},
			},
		},
	}

	t.Run("without gpu resource", func(t *testing.T) {
		podSpec := &v1.PodSpec{}
		ApplyGPUNodeSelectors(
			podSpec,
			&core.GPUAccelerator{Device: "nvidia-tesla-a100"},
		)
		assert.Nil(t, podSpec.Affinity)
	})

	t.Run("with gpu device spec only", func(t *testing.T) {
		podSpec := basePodSpec.DeepCopy()
		ApplyGPUNodeSelectors(
			podSpec,
			&core.GPUAccelerator{Device: "nvidia-tesla-a100"},
		)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "gpu-device",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"nvidia-tesla-a100"},
						},
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
		assert.EqualValues(
			t,
			[]v1.Toleration{
				{
					Key:      "gpu-device",
					Value:    "nvidia-tesla-a100",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
			},
			podSpec.Tolerations,
		)
	})

	// The ray plugin re-applies GPU node selectors after merging a group's custom pod
	// spec, so a second application on the same pod spec must not duplicate the node
	// selector requirements or tolerations.
	t.Run("is idempotent", func(t *testing.T) {
		podSpec := basePodSpec.DeepCopy()
		accelerator := &core.GPUAccelerator{
			Device: "nvidia-tesla-a100",
			PartitionSizeValue: &core.GPUAccelerator_PartitionSize{
				PartitionSize: "1g.5gb",
			},
		}
		ApplyGPUNodeSelectors(podSpec, accelerator)
		applied := podSpec.DeepCopy()
		ApplyGPUNodeSelectors(podSpec, accelerator)
		assert.EqualValues(t, applied.Affinity, podSpec.Affinity)
		assert.EqualValues(t, applied.Tolerations, podSpec.Tolerations)
	})

	t.Run("with gpu device and partition size spec", func(t *testing.T) {
		podSpec := basePodSpec.DeepCopy()
		ApplyGPUNodeSelectors(
			podSpec,
			&core.GPUAccelerator{
				Device: "nvidia-tesla-a100",
				PartitionSizeValue: &core.GPUAccelerator_PartitionSize{
					PartitionSize: "1g.5gb",
				},
			},
		)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "gpu-device",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"nvidia-tesla-a100"},
						},
						{
							Key:      "gpu-partition-size",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"1g.5gb"},
						},
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
		assert.EqualValues(
			t,
			[]v1.Toleration{
				{
					Key:      "gpu-device",
					Value:    "nvidia-tesla-a100",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
				{
					Key:      "gpu-partition-size",
					Value:    "1g.5gb",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
			},
			podSpec.Tolerations,
		)
	})

	t.Run("with unpartitioned gpu device spec", func(t *testing.T) {
		podSpec := basePodSpec.DeepCopy()
		ApplyGPUNodeSelectors(
			podSpec,
			&core.GPUAccelerator{
				Device: "nvidia-tesla-a100",
				PartitionSizeValue: &core.GPUAccelerator_Unpartitioned{
					Unpartitioned: true,
				},
			},
		)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "gpu-device",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"nvidia-tesla-a100"},
						},
						{
							Key:      "gpu-partition-size",
							Operator: v1.NodeSelectorOpDoesNotExist,
						},
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
		assert.EqualValues(
			t,
			[]v1.Toleration{
				{
					Key:      "gpu-device",
					Value:    "nvidia-tesla-a100",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
			},
			podSpec.Tolerations,
		)
	})

	t.Run("with unpartitioned gpu device spec with custom node selector and toleration", func(t *testing.T) {
		gpuUnpartitionedNodeSelectorRequirement := v1.NodeSelectorRequirement{
			Key:      "gpu-unpartitioned",
			Operator: v1.NodeSelectorOpIn,
			Values:   []string{"true"},
		}
		gpuUnpartitionedToleration := v1.Toleration{
			Key:      "gpu-unpartitioned",
			Value:    "true",
			Operator: v1.TolerationOpEqual,
			Effect:   v1.TaintEffectNoSchedule,
		}
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			GpuResourceName:                         "nvidia.com/gpu",
			GpuDeviceNodeLabel:                      "gpu-device",
			GpuPartitionSizeNodeLabel:               "gpu-partition-size",
			GpuUnpartitionedNodeSelectorRequirement: &gpuUnpartitionedNodeSelectorRequirement,
			GpuUnpartitionedToleration:              &gpuUnpartitionedToleration,
		}))

		podSpec := basePodSpec.DeepCopy()
		ApplyGPUNodeSelectors(
			podSpec,
			&core.GPUAccelerator{
				Device: "nvidia-tesla-a100",
				PartitionSizeValue: &core.GPUAccelerator_Unpartitioned{
					Unpartitioned: true,
				},
			},
		)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "gpu-device",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"nvidia-tesla-a100"},
						},
						gpuUnpartitionedNodeSelectorRequirement,
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
		assert.EqualValues(
			t,
			[]v1.Toleration{
				{
					Key:      "gpu-device",
					Value:    "nvidia-tesla-a100",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
				gpuUnpartitionedToleration,
			},
			podSpec.Tolerations,
		)
	})

	t.Run("with friendly device name normalization - NVIDIA H100", func(t *testing.T) {
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			GpuResourceName:           "nvidia.com/gpu",
			GpuDeviceNodeLabel:        "gpu-device",
			GpuPartitionSizeNodeLabel: "gpu-partition-size",
			AcceleratorDevices: map[string]string{
				"H100": "nvidia-h100",
				"A100": "nvidia-tesla-a100",
			},
		}))

		podSpec := basePodSpec.DeepCopy()
		ApplyGPUNodeSelectors(
			podSpec,
			&core.GPUAccelerator{Device: "H100"}, // Friendly name
		)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "gpu-device",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"nvidia-h100"}, // Normalized name
						},
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
		assert.EqualValues(
			t,
			[]v1.Toleration{
				{
					Key:      "gpu-device",
					Value:    "nvidia-h100", // Normalized name
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
			},
			podSpec.Tolerations,
		)
	})

	t.Run("with friendly device name normalization - case insensitive", func(t *testing.T) {
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			GpuResourceName:           "nvidia.com/gpu",
			GpuDeviceNodeLabel:        "gpu-device",
			GpuPartitionSizeNodeLabel: "gpu-partition-size",
			AcceleratorDevices: map[string]string{
				"H100": "nvidia-h100",
			},
		}))

		podSpec := basePodSpec.DeepCopy()
		ApplyGPUNodeSelectors(
			podSpec,
			&core.GPUAccelerator{Device: "h100"}, // Lowercase friendly name
		)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "gpu-device",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"nvidia-h100"}, // Still normalized correctly
						},
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
	})

	t.Run("with friendly device name normalization - Google TPU", func(t *testing.T) {
		// Configure for TPU usage
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			GpuResourceName:           "google.com/tpu",
			GpuDeviceNodeLabel:        "tpu-device",
			GpuPartitionSizeNodeLabel: "tpu-partition-size",
			AcceleratorDevices: map[string]string{
				"V5E": "tpu-v5-lite-podslice",
				"V5P": "tpu-v5p-slice",
			},
		}))

		tpuPodSpec := &v1.PodSpec{
			Containers: []v1.Container{
				{
					Resources: v1.ResourceRequirements{
						Limits: v1.ResourceList{
							"google.com/tpu": resource.MustParse("4"),
						},
					},
				},
			},
		}

		ApplyGPUNodeSelectors(
			tpuPodSpec,
			&core.GPUAccelerator{Device: "V5E"}, // Friendly name for TPU
		)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "tpu-device",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"tpu-v5-lite-podslice"}, // Normalized TPU name
						},
					},
				},
			},
			tpuPodSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
	})

	t.Run("with unmapped device uses device name as-is", func(t *testing.T) {
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			GpuResourceName:           "nvidia.com/gpu",
			GpuDeviceNodeLabel:        "gpu-device",
			GpuPartitionSizeNodeLabel: "gpu-partition-size",
			AcceleratorDevices:        map[string]string{}, // Empty mapping
		}))

		podSpec := basePodSpec.DeepCopy()
		ApplyGPUNodeSelectors(
			podSpec,
			&core.GPUAccelerator{Device: "custom-gpu-device"},
		)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "gpu-device",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"custom-gpu-device"}, // Used as-is since not in mapping
						},
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
	})
}

func TestApplyGPUNodeSelectors_DeviceClassOverrides(t *testing.T) {
	// Test device class specific configuration overrides

	t.Run("Google TPU with device class specific config", func(t *testing.T) {
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			GpuResourceName:           "nvidia.com/gpu",
			GpuDeviceNodeLabel:        "k8s.amazonaws.com/accelerator",
			GpuPartitionSizeNodeLabel: "k8s.amazonaws.com/gpu-partition-size",
			AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
				"GOOGLE_TPU": {
					ResourceName:           "google.com/tpu",
					DeviceNodeLabel:        "cloud.google.com/gke-tpu-accelerator",
					PartitionSizeNodeLabel: "cloud.google.com/gke-tpu-topology",
				},
			},
			AcceleratorDevices: map[string]string{
				"V5E": "tpu-v5-lite-podslice",
			},
		}))

		tpuPodSpec := &v1.PodSpec{
			Containers: []v1.Container{
				{
					Resources: v1.ResourceRequirements{
						Limits: v1.ResourceList{
							"google.com/tpu": resource.MustParse("4"),
						},
					},
				},
			},
		}

		ApplyGPUNodeSelectors(
			tpuPodSpec,
			&core.GPUAccelerator{
				Device:      "V5E",
				DeviceClass: core.GPUAccelerator_GOOGLE_TPU,
			},
		)

		// Verify it uses Google-specific node labels instead of AWS labels
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "cloud.google.com/gke-tpu-accelerator",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"tpu-v5-lite-podslice"},
						},
					},
				},
			},
			tpuPodSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
		assert.EqualValues(
			t,
			[]v1.Toleration{
				{
					Key:      "cloud.google.com/gke-tpu-accelerator",
					Value:    "tpu-v5-lite-podslice",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
			},
			tpuPodSpec.Tolerations,
		)
	})

	t.Run("NVIDIA GPU fallback to global config", func(t *testing.T) {
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			GpuResourceName:           "nvidia.com/gpu",
			GpuDeviceNodeLabel:        "k8s.amazonaws.com/accelerator",
			GpuPartitionSizeNodeLabel: "k8s.amazonaws.com/gpu-partition-size",
			AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
				"NVIDIA_GPU": {
					ResourceName: "nvidia.com/gpu",
					// DeviceNodeLabel not specified - should fallback to global
				},
			},
			AcceleratorDevices: map[string]string{
				"A100": "nvidia-tesla-a100",
			},
		}))

		podSpec := &v1.PodSpec{
			Containers: []v1.Container{
				{
					Resources: v1.ResourceRequirements{
						Limits: v1.ResourceList{
							"nvidia.com/gpu": resource.MustParse("1"),
						},
					},
				},
			},
		}

		ApplyGPUNodeSelectors(
			podSpec,
			&core.GPUAccelerator{
				Device:      "A100",
				DeviceClass: core.GPUAccelerator_NVIDIA_GPU,
			},
		)

		// Verify it falls back to global GpuDeviceNodeLabel
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "k8s.amazonaws.com/accelerator",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"nvidia-tesla-a100"},
						},
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
	})

	t.Run("TPU with partition size", func(t *testing.T) {
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			GpuResourceName:           "nvidia.com/gpu",
			GpuDeviceNodeLabel:        "k8s.amazonaws.com/accelerator",
			GpuPartitionSizeNodeLabel: "k8s.amazonaws.com/gpu-partition-size",
			AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
				"GOOGLE_TPU": {
					ResourceName:           "google.com/tpu",
					DeviceNodeLabel:        "cloud.google.com/gke-tpu-accelerator",
					PartitionSizeNodeLabel: "cloud.google.com/gke-tpu-topology",
				},
			},
			AcceleratorDevices: map[string]string{
				"V5P": "tpu-v5p-slice",
			},
		}))

		tpuPodSpec := &v1.PodSpec{
			Containers: []v1.Container{
				{
					Resources: v1.ResourceRequirements{
						Limits: v1.ResourceList{
							"google.com/tpu": resource.MustParse("8"),
						},
					},
				},
			},
		}

		ApplyGPUNodeSelectors(
			tpuPodSpec,
			&core.GPUAccelerator{
				Device:      "V5P",
				DeviceClass: core.GPUAccelerator_GOOGLE_TPU,
				PartitionSizeValue: &core.GPUAccelerator_PartitionSize{
					PartitionSize: "2x2x2",
				},
			},
		)

		// Verify it uses Google-specific topology label
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "cloud.google.com/gke-tpu-accelerator",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"tpu-v5p-slice"},
						},
						{
							Key:      "cloud.google.com/gke-tpu-topology",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"2x2x2"},
						},
					},
				},
			},
			tpuPodSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
		assert.EqualValues(
			t,
			[]v1.Toleration{
				{
					Key:      "cloud.google.com/gke-tpu-accelerator",
					Value:    "tpu-v5p-slice",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
				{
					Key:      "cloud.google.com/gke-tpu-topology",
					Value:    "2x2x2",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
			},
			tpuPodSpec.Tolerations,
		)
	})

	t.Run("NVIDIA GPU unpartitioned with custom node selector and toleration", func(t *testing.T) {
		gpuUnpartitionedNodeSelectorRequirement := v1.NodeSelectorRequirement{
			Key:      "gpu-unpartitioned",
			Operator: v1.NodeSelectorOpIn,
			Values:   []string{"true"},
		}
		gpuUnpartitionedToleration := v1.Toleration{
			Key:      "gpu-unpartitioned",
			Value:    "true",
			Operator: v1.TolerationOpEqual,
			Effect:   v1.TaintEffectNoSchedule,
		}

		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			GpuResourceName:           "nvidia.com/gpu",
			GpuDeviceNodeLabel:        "k8s.amazonaws.com/accelerator",
			GpuPartitionSizeNodeLabel: "k8s.amazonaws.com/gpu-partition-size",
			AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
				"NVIDIA_GPU": {
					ResourceName:                         "nvidia.com/gpu",
					DeviceNodeLabel:                      "k8s.amazonaws.com/accelerator",
					PartitionSizeNodeLabel:               "k8s.amazonaws.com/gpu-partition-size",
					UnpartitionedNodeSelectorRequirement: &gpuUnpartitionedNodeSelectorRequirement,
					UnpartitionedToleration:              &gpuUnpartitionedToleration,
				},
			},
			AcceleratorDevices: map[string]string{
				"A100": "nvidia-tesla-a100",
			},
		}))

		podSpec := &v1.PodSpec{
			Containers: []v1.Container{
				{
					Resources: v1.ResourceRequirements{
						Limits: v1.ResourceList{
							"nvidia.com/gpu": resource.MustParse("1"),
						},
					},
				},
			},
		}

		ApplyGPUNodeSelectors(
			podSpec,
			&core.GPUAccelerator{
				Device:      "A100",
				DeviceClass: core.GPUAccelerator_NVIDIA_GPU,
				PartitionSizeValue: &core.GPUAccelerator_Unpartitioned{
					Unpartitioned: true,
				},
			},
		)

		// Verify it uses device-class-specific unpartitioned config
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "k8s.amazonaws.com/accelerator",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"nvidia-tesla-a100"},
						},
						gpuUnpartitionedNodeSelectorRequirement,
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
		assert.EqualValues(
			t,
			[]v1.Toleration{
				{
					Key:      "k8s.amazonaws.com/accelerator",
					Value:    "nvidia-tesla-a100",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
				gpuUnpartitionedToleration,
			},
			podSpec.Tolerations,
		)
	})

	t.Run("NVIDIA GPU unpartitioned with fallback to default behavior", func(t *testing.T) {
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			GpuResourceName:           "nvidia.com/gpu",
			GpuDeviceNodeLabel:        "k8s.amazonaws.com/accelerator",
			GpuPartitionSizeNodeLabel: "k8s.amazonaws.com/gpu-partition-size",
			AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
				"NVIDIA_GPU": {
					ResourceName:           "nvidia.com/gpu",
					DeviceNodeLabel:        "k8s.amazonaws.com/accelerator",
					PartitionSizeNodeLabel: "k8s.amazonaws.com/gpu-partition-size",
					// No unpartitioned config - should use default DoesNotExist behavior
				},
			},
			AcceleratorDevices: map[string]string{
				"A100": "nvidia-tesla-a100",
			},
		}))

		podSpec := &v1.PodSpec{
			Containers: []v1.Container{
				{
					Resources: v1.ResourceRequirements{
						Limits: v1.ResourceList{
							"nvidia.com/gpu": resource.MustParse("1"),
						},
					},
				},
			},
		}

		ApplyGPUNodeSelectors(
			podSpec,
			&core.GPUAccelerator{
				Device:      "A100",
				DeviceClass: core.GPUAccelerator_NVIDIA_GPU,
				PartitionSizeValue: &core.GPUAccelerator_Unpartitioned{
					Unpartitioned: true,
				},
			},
		)

		// Verify it uses default DoesNotExist behavior with GPU partition size label
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "k8s.amazonaws.com/accelerator",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"nvidia-tesla-a100"},
						},
						{
							Key:      "k8s.amazonaws.com/gpu-partition-size",
							Operator: v1.NodeSelectorOpDoesNotExist,
						},
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
	})

	t.Run("Partial device class config merges with global defaults", func(t *testing.T) {
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			GpuResourceName:           "nvidia.com/gpu",
			GpuDeviceNodeLabel:        "k8s.amazonaws.com/accelerator",
			GpuPartitionSizeNodeLabel: "k8s.amazonaws.com/gpu-partition-size",
			AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
				"NVIDIA_GPU": {
					ResourceName:    "nvidia.com/gpu",
					DeviceNodeLabel: "nvidia.com/gpu.present",
					// PartitionSizeNodeLabel not specified - should fall back to global
				},
			},
			AcceleratorDevices: map[string]string{
				"A100": "nvidia-tesla-a100",
			},
		}))

		podSpec := &v1.PodSpec{
			Containers: []v1.Container{
				{
					Resources: v1.ResourceRequirements{
						Limits: v1.ResourceList{
							"nvidia.com/gpu": resource.MustParse("1"),
						},
					},
				},
			},
		}

		ApplyGPUNodeSelectors(
			podSpec,
			&core.GPUAccelerator{
				Device:      "A100",
				DeviceClass: core.GPUAccelerator_NVIDIA_GPU,
				PartitionSizeValue: &core.GPUAccelerator_PartitionSize{
					PartitionSize: "1g.5gb",
				},
			},
		)

		// Verify it uses NVIDIA-specific device label but falls back to global partition label
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "nvidia.com/gpu.present",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"nvidia-tesla-a100"},
						},
						{
							// Falls back to global partition size label
							Key:      "k8s.amazonaws.com/gpu-partition-size",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"1g.5gb"},
						},
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
		assert.EqualValues(
			t,
			[]v1.Toleration{
				{
					Key:      "nvidia.com/gpu.present",
					Value:    "nvidia-tesla-a100",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
				{
					Key:      "k8s.amazonaws.com/gpu-partition-size",
					Value:    "1g.5gb",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
			},
			podSpec.Tolerations,
		)
	})
}

func TestApplyAcceleratorDeviceClassPodTemplate(t *testing.T) {
	ctx := context.Background()

	t.Run("nil handling", func(t *testing.T) {
		// Sub-test: Nil extendedResources returns immediately
		t.Run("nil extendedResources", func(t *testing.T) {
			podSpec := &v1.PodSpec{SchedulerName: "original"}
			podSpec, err := applyAcceleratorDeviceClassPodTemplate(
				ctx,
				podSpec,
				nil, // nil extendedResources
				"primary",
				"primary-init",
			)
			assert.NoError(t, err)
			assert.Equal(t, "original", podSpec.SchedulerName)
		})

		// Sub-test: Nil accelerator returns immediately
		t.Run("nil accelerator", func(t *testing.T) {
			podSpec := &v1.PodSpec{SchedulerName: "original"}
			podSpec, err := applyAcceleratorDeviceClassPodTemplate(
				ctx,
				podSpec,
				&core.ExtendedResources{},
				"primary",
				"primary-init",
			)
			assert.NoError(t, err)
			assert.Equal(t, "original", podSpec.SchedulerName)
		})

		// Sub-test: Nil PodTemplate does nothing
		t.Run("nil PodTemplate", func(t *testing.T) {
			assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
				AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
					"NVIDIA_GPU": {
						ResourceName: "nvidia.com/gpu",
						// PodTemplate: nil
					},
				},
			}))

			podSpec := &v1.PodSpec{SchedulerName: "original"}
			podSpec, err := applyAcceleratorDeviceClassPodTemplate(
				ctx,
				podSpec,
				&core.ExtendedResources{
					GpuAccelerator: &core.GPUAccelerator{
						DeviceClass: core.GPUAccelerator_NVIDIA_GPU,
					},
				},
				"primary",
				"primary-init",
			)
			assert.NoError(t, err)
			assert.Equal(t, "original", podSpec.SchedulerName)
		})
	})

	t.Run("scalar field merge behavior", func(t *testing.T) {
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
				"NVIDIA_GPU": {
					ResourceName: "nvidia.com/gpu",
					PodTemplate: &v1.PodTemplate{
						Template: v1.PodTemplateSpec{
							Spec: v1.PodSpec{
								SchedulerName: "volcano", // Device class default
							},
						},
					},
				},
			},
		}))

		// Sub-test: Task value overrides device class default
		t.Run("task overrides device class", func(t *testing.T) {
			podSpec := &v1.PodSpec{SchedulerName: "default-scheduler"} // Task-specific value
			podSpec, err := applyAcceleratorDeviceClassPodTemplate(
				ctx,
				podSpec,
				&core.ExtendedResources{
					GpuAccelerator: &core.GPUAccelerator{
						DeviceClass: core.GPUAccelerator_NVIDIA_GPU,
					},
				},
				"primary",
				"primary-init",
			)
			assert.NoError(t, err)
			// Task value should win (BASE semantics)
			assert.Equal(t, "default-scheduler", podSpec.SchedulerName)
		})

		// Sub-test: Device class default applies when task doesn't set value
		t.Run("device class applies when task unset", func(t *testing.T) {
			podSpec := &v1.PodSpec{} // Task doesn't set schedulerName
			podSpec, err := applyAcceleratorDeviceClassPodTemplate(
				ctx,
				podSpec,
				&core.ExtendedResources{
					GpuAccelerator: &core.GPUAccelerator{
						DeviceClass: core.GPUAccelerator_NVIDIA_GPU,
					},
				},
				"primary",
				"primary-init",
			)
			assert.NoError(t, err)
			// Device class default should apply
			assert.Equal(t, "volcano", podSpec.SchedulerName)
		})
	})

	t.Run("merge semantics validation", func(t *testing.T) {
		// Single comprehensive test validating slice append and map merge behaviors
		overrideToleration := v1.Toleration{
			Key:      "tpu-topology",
			Operator: v1.TolerationOpExists,
			Effect:   v1.TaintEffectNoSchedule,
		}
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
				"GOOGLE_TPU": {
					ResourceName: "google.com/tpu",
					PodTemplate: &v1.PodTemplate{
						Template: v1.PodTemplateSpec{
							Spec: v1.PodSpec{
								Tolerations: []v1.Toleration{overrideToleration},
								NodeSelector: map[string]string{
									"new-key":      "new-value",
									"existing-key": "default-value",
								},
							},
						},
					},
				},
			},
		}))

		existingToleration := v1.Toleration{
			Key:      "interruptible",
			Value:    "true",
			Operator: v1.TolerationOpEqual,
			Effect:   v1.TaintEffectNoSchedule,
		}
		podSpec := &v1.PodSpec{
			Tolerations: []v1.Toleration{existingToleration},
			NodeSelector: map[string]string{
				"existing-key": "task-value",
				"keep-key":     "keep-value",
			},
		}

		podSpec, err := applyAcceleratorDeviceClassPodTemplate(
			ctx,
			podSpec,
			&core.ExtendedResources{
				GpuAccelerator: &core.GPUAccelerator{
					DeviceClass: core.GPUAccelerator_GOOGLE_TPU,
				},
			},
			"primary",
			"primary-init",
		)
		assert.NoError(t, err)

		// Validate slice append: tolerations from both device class and task
		assert.Len(t, podSpec.Tolerations, 2)
		assert.Contains(t, podSpec.Tolerations, existingToleration)
		assert.Contains(t, podSpec.Tolerations, overrideToleration)

		// Validate map merge: task values win for conflicts, device class adds new keys
		assert.Len(t, podSpec.NodeSelector, 3)
		assert.Equal(t, "task-value", podSpec.NodeSelector["existing-key"]) // Task wins
		assert.Equal(t, "keep-value", podSpec.NodeSelector["keep-key"])     // Task only
		assert.Equal(t, "new-value", podSpec.NodeSelector["new-key"])       // Device class adds
	})

	t.Run("default container template affects all containers", func(t *testing.T) {
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
				"NVIDIA_GPU": {
					ResourceName: "nvidia.com/gpu",
					PodTemplate: &v1.PodTemplate{
						Template: v1.PodTemplateSpec{
							Spec: v1.PodSpec{
								Containers: []v1.Container{
									{
										Name: "default",
										Env: []v1.EnvVar{
											{Name: "NVIDIA_VISIBLE_DEVICES", Value: "all"},
											{Name: "NCCL_DEBUG", Value: "INFO"},
										},
									},
								},
							},
						},
					},
				},
			},
		}))

		podSpec := &v1.PodSpec{
			Containers: []v1.Container{
				{Name: "main", Image: "app:1.0"},
				{Name: "sidecar", Image: "monitor:1.0"},
			},
		}

		podSpec, err := applyAcceleratorDeviceClassPodTemplate(
			ctx,
			podSpec,
			&core.ExtendedResources{
				GpuAccelerator: &core.GPUAccelerator{
					DeviceClass: core.GPUAccelerator_NVIDIA_GPU,
				},
			},
			"main",
			"main-init",
		)
		assert.NoError(t, err)

		// Both containers should have the env vars from the default template
		assert.Len(t, podSpec.Containers, 2)
		for i, container := range podSpec.Containers {
			assert.Contains(t, container.Env, v1.EnvVar{Name: "NVIDIA_VISIBLE_DEVICES", Value: "all"},
				"Container %d (%s) missing env var", i, container.Name)
			assert.Contains(t, container.Env, v1.EnvVar{Name: "NCCL_DEBUG", Value: "INFO"},
				"Container %d (%s) missing env var", i, container.Name)
		}
	})

	t.Run("primary container template affects only primary container", func(t *testing.T) {
		gpuLimit := resource.MustParse("8")
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
				"NVIDIA_GPU": {
					ResourceName: "nvidia.com/gpu",
					PodTemplate: &v1.PodTemplate{
						Template: v1.PodTemplateSpec{
							Spec: v1.PodSpec{
								Containers: []v1.Container{
									{
										Name: "primary",
										Env: []v1.EnvVar{
											{Name: "CUDA_VISIBLE_DEVICES", Value: "all"},
										},
										Resources: v1.ResourceRequirements{
											Limits: v1.ResourceList{
												v1.ResourceName("nvidia.com/gpu"): gpuLimit,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}))

		podSpec := &v1.PodSpec{
			Containers: []v1.Container{
				{Name: "workload", Image: "gpu-app:1.0"},
				{Name: "metrics", Image: "prometheus:1.0"},
			},
		}

		podSpec, err := applyAcceleratorDeviceClassPodTemplate(
			ctx,
			podSpec,
			&core.ExtendedResources{
				GpuAccelerator: &core.GPUAccelerator{
					DeviceClass: core.GPUAccelerator_NVIDIA_GPU,
				},
			},
			"workload",
			"workload-init",
		)
		assert.NoError(t, err)

		// Primary container should have the template applied
		assert.Contains(t, podSpec.Containers[0].Env, v1.EnvVar{Name: "CUDA_VISIBLE_DEVICES", Value: "all"})
		gpuResource := podSpec.Containers[0].Resources.Limits[v1.ResourceName("nvidia.com/gpu")]
		assert.Equal(t, "8", gpuResource.String())

		// Sidecar should NOT have the template
		assert.NotContains(t, podSpec.Containers[1].Env, v1.EnvVar{Name: "CUDA_VISIBLE_DEVICES", Value: "all"})
		assert.Empty(t, podSpec.Containers[1].Resources.Limits)
	})

	t.Run("both default and primary templates merge correctly", func(t *testing.T) {
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
				"GOOGLE_TPU": {
					ResourceName: "google.com/tpu",
					PodTemplate: &v1.PodTemplate{
						Template: v1.PodTemplateSpec{
							Spec: v1.PodSpec{
								Containers: []v1.Container{
									{
										Name: "default",
										Env: []v1.EnvVar{
											{Name: "BASE_VAR", Value: "from-default"},
											{Name: "SHARED_VAR", Value: "shared"},
										},
										ImagePullPolicy: v1.PullAlways,
									},
									{
										Name: "primary",
										Env: []v1.EnvVar{
											{Name: "BASE_VAR", Value: "from-primary"},
											{Name: "PRIMARY_ONLY", Value: "primary-value"},
										},
									},
								},
							},
						},
					},
				},
			},
		}))

		podSpec := &v1.PodSpec{
			Containers: []v1.Container{
				{Name: "trainer", Image: "tpu-trainer:1.0"},
				{Name: "logger", Image: "log-collector:1.0"},
			},
		}

		podSpec, err := applyAcceleratorDeviceClassPodTemplate(
			ctx,
			podSpec,
			&core.ExtendedResources{
				GpuAccelerator: &core.GPUAccelerator{
					DeviceClass: core.GPUAccelerator_GOOGLE_TPU,
				},
			},
			"trainer",
			"trainer-init",
		)
		assert.NoError(t, err)

		// Primary container: primary template overrides default for BASE_VAR
		primaryContainer := podSpec.Containers[0]
		assert.Equal(t, v1.PullAlways, primaryContainer.ImagePullPolicy)                                  // from default
		assert.Contains(t, primaryContainer.Env, v1.EnvVar{Name: "BASE_VAR", Value: "from-primary"})      // primary wins
		assert.Contains(t, primaryContainer.Env, v1.EnvVar{Name: "SHARED_VAR", Value: "shared"})          // from default
		assert.Contains(t, primaryContainer.Env, v1.EnvVar{Name: "PRIMARY_ONLY", Value: "primary-value"}) // from primary

		// Non-primary container: only gets default template
		sidecarContainer := podSpec.Containers[1]
		assert.Equal(t, v1.PullAlways, sidecarContainer.ImagePullPolicy)
		assert.Contains(t, sidecarContainer.Env, v1.EnvVar{Name: "BASE_VAR", Value: "from-default"})
		assert.Contains(t, sidecarContainer.Env, v1.EnvVar{Name: "SHARED_VAR", Value: "shared"})
		assert.NotContains(t, sidecarContainer.Env, v1.EnvVar{Name: "PRIMARY_ONLY", Value: "primary-value"})
	})
}

func updatePod(t *testing.T) {
	taskExecutionMetadata := dummyTaskExecutionMetadata(&v1.ResourceRequirements{
		Limits: v1.ResourceList{
			v1.ResourceCPU:              resource.MustParse("1024m"),
			v1.ResourceEphemeralStorage: resource.MustParse("100M"),
		},
		Requests: v1.ResourceList{
			v1.ResourceCPU:              resource.MustParse("1024m"),
			v1.ResourceEphemeralStorage: resource.MustParse("100M"),
		},
	}, nil, "", nil)

	pod := &v1.Pod{
		Spec: v1.PodSpec{
			Tolerations: []v1.Toleration{
				{
					Key:   "my toleration key",
					Value: "my toleration value",
				},
			},
			NodeSelector: map[string]string{
				"user": "also configured",
			},
		},
	}
	UpdatePod(taskExecutionMetadata, []v1.ResourceRequirements{}, &pod.Spec)
	assert.Equal(t, v1.RestartPolicyNever, pod.Spec.RestartPolicy)
	for _, tol := range pod.Spec.Tolerations {
		switch tol.Key {
		case "x/flyte":
			assert.Equal(t, tol.Value, "interruptible")
			assert.Equal(t, tol.Operator, v1.TolerationOperator("Equal"))
			assert.Equal(t, tol.Effect, v1.TaintEffect("NoSchedule"))
		case "my toleration key":
			assert.Equal(t, tol.Value, "my toleration value")
		default:
			t.Fatalf("unexpected toleration [%+v]", tol)
		}
	}
	assert.Equal(t, "service-account", pod.Spec.ServiceAccountName)
	assert.Equal(t, "flyte-scheduler", pod.Spec.SchedulerName)
	assert.Len(t, pod.Spec.Tolerations, 2)
	assert.EqualValues(t, map[string]string{
		"x/interruptible": "true",
		"user":            "also configured",
	}, pod.Spec.NodeSelector)
	assert.EqualValues(
		t,
		[]v1.NodeSelectorTerm{
			{
				MatchExpressions: []v1.NodeSelectorRequirement{
					{
						Key:      "x/interruptible",
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{"true"},
					},
				},
			},
		},
		pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
	)
}

func TestUpdatePodWithDefaultAffinityAndInterruptibleNodeSelectorRequirement(t *testing.T) {
	taskExecutionMetadata := dummyTaskExecutionMetadata(&v1.ResourceRequirements{}, nil, "", nil)
	assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
		DefaultAffinity: &v1.Affinity{
			NodeAffinity: &v1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{
					NodeSelectorTerms: []v1.NodeSelectorTerm{
						{
							MatchExpressions: []v1.NodeSelectorRequirement{
								{
									Key:      "default node affinity",
									Operator: v1.NodeSelectorOpIn,
									Values:   []string{"exists"},
								},
							},
						},
					},
				},
			},
		},
		InterruptibleNodeSelectorRequirement: &v1.NodeSelectorRequirement{
			Key:      "x/interruptible",
			Operator: v1.NodeSelectorOpIn,
			Values:   []string{"true"},
		},
	}))
	for i := 0; i < 3; i++ {
		podSpec := v1.PodSpec{}
		UpdatePod(taskExecutionMetadata, []v1.ResourceRequirements{}, &podSpec)
		assert.EqualValues(
			t,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "default node affinity",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"exists"},
						},
						{
							Key:      "x/interruptible",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"true"},
						},
					},
				},
			},
			podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		)
	}
}

func toK8sPodInterruptible(t *testing.T) {
	ctx := context.TODO()

	x := dummyExecContext(dummyTaskTemplate(), &v1.ResourceRequirements{
		Limits: v1.ResourceList{
			v1.ResourceCPU:              resource.MustParse("1024m"),
			v1.ResourceEphemeralStorage: resource.MustParse("100M"),
			ResourceNvidiaGPU:           resource.MustParse("1"),
		},
		Requests: v1.ResourceList{
			v1.ResourceCPU:              resource.MustParse("1024m"),
			v1.ResourceEphemeralStorage: resource.MustParse("100M"),
		},
	}, nil, "", nil)

	p, _, _, err := ToK8sPodSpec(ctx, x)
	assert.NoError(t, err)
	assert.Len(t, p.Tolerations, 2)
	assert.Equal(t, "x/flyte", p.Tolerations[1].Key)
	assert.Equal(t, "interruptible", p.Tolerations[1].Value)
	assert.Equal(t, 2, len(p.NodeSelector))
	assert.Equal(t, "true", p.NodeSelector["x/interruptible"])
	assert.EqualValues(
		t,
		[]v1.NodeSelectorTerm{
			{
				MatchExpressions: []v1.NodeSelectorRequirement{
					{
						Key:      "x/interruptible",
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{"true"},
					},
				},
			},
		},
		p.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
	)
}

func TestToK8sPod(t *testing.T) {
	ctx := context.TODO()

	tolGPU := v1.Toleration{
		Key:      "flyte/gpu",
		Value:    "dedicated",
		Operator: v1.TolerationOpEqual,
		Effect:   v1.TaintEffectNoSchedule,
	}

	tolEphemeralStorage := v1.Toleration{
		Key:      "ephemeral-storage",
		Value:    "dedicated",
		Operator: v1.TolerationOpExists,
		Effect:   v1.TaintEffectNoSchedule,
	}

	assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
		ResourceTolerations: map[v1.ResourceName][]v1.Toleration{
			v1.ResourceEphemeralStorage: {tolEphemeralStorage},
			ResourceNvidiaGPU:           {tolGPU},
		},
		DefaultCPURequest:    resource.MustParse("1024m"),
		DefaultMemoryRequest: resource.MustParse("1024Mi"),
	}))

	op := &pluginsIOMock.OutputFilePaths{}
	op.EXPECT().GetOutputPrefixPath().Return(storage.DataReference(""))
	op.EXPECT().GetRawOutputPrefix().Return(storage.DataReference(""))

	t.Run("WithGPU", func(t *testing.T) {
		x := dummyExecContext(dummyTaskTemplate(), &v1.ResourceRequirements{
			Limits: v1.ResourceList{
				v1.ResourceCPU:              resource.MustParse("1024m"),
				v1.ResourceEphemeralStorage: resource.MustParse("100M"),
				ResourceNvidiaGPU:           resource.MustParse("1"),
			},
			Requests: v1.ResourceList{
				v1.ResourceCPU:              resource.MustParse("1024m"),
				v1.ResourceEphemeralStorage: resource.MustParse("100M"),
			},
		}, nil, "", nil)

		p, _, _, err := ToK8sPodSpec(ctx, x)
		assert.NoError(t, err)
		assert.Equal(t, len(p.Tolerations), 2)
	})

	t.Run("NoGPU", func(t *testing.T) {
		x := dummyExecContext(dummyTaskTemplate(), &v1.ResourceRequirements{
			Limits: v1.ResourceList{
				v1.ResourceCPU:              resource.MustParse("1024m"),
				v1.ResourceEphemeralStorage: resource.MustParse("100M"),
			},
			Requests: v1.ResourceList{
				v1.ResourceCPU:              resource.MustParse("1024m"),
				v1.ResourceEphemeralStorage: resource.MustParse("100M"),
			},
		}, nil, "", nil)

		p, _, _, err := ToK8sPodSpec(ctx, x)
		assert.NoError(t, err)
		assert.Equal(t, len(p.Tolerations), 1)
		assert.Equal(t, "some-acceptable-name", p.Containers[0].Name)
	})

	t.Run("Default toleration, selector, scheduler", func(t *testing.T) {
		x := dummyExecContext(dummyTaskTemplate(), &v1.ResourceRequirements{
			Limits: v1.ResourceList{
				v1.ResourceCPU:              resource.MustParse("1024m"),
				v1.ResourceEphemeralStorage: resource.MustParse("100M"),
			},
			Requests: v1.ResourceList{
				v1.ResourceCPU:              resource.MustParse("1024m"),
				v1.ResourceEphemeralStorage: resource.MustParse("100M"),
			},
		}, nil, "", nil)

		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			DefaultNodeSelector: map[string]string{
				"nodeId": "123",
			},
			SchedulerName:        "myScheduler",
			DefaultCPURequest:    resource.MustParse("1024m"),
			DefaultMemoryRequest: resource.MustParse("1024Mi"),
		}))

		p, _, _, err := ToK8sPodSpec(ctx, x)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(p.NodeSelector))
		assert.Equal(t, "myScheduler", p.SchedulerName)
		assert.Equal(t, "some-acceptable-name", p.Containers[0].Name)
		assert.Nil(t, p.SecurityContext)
	})

	t.Run("default-pod-sec-ctx", func(t *testing.T) {
		v := int64(1000)
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			DefaultPodSecurityContext: &v1.PodSecurityContext{
				RunAsGroup: &v,
			},
		}))

		x := dummyExecContext(dummyTaskTemplate(), &v1.ResourceRequirements{}, nil, "", nil)
		p, _, _, err := ToK8sPodSpec(ctx, x)
		assert.NoError(t, err)
		assert.NotNil(t, p.SecurityContext)
		assert.Equal(t, *p.SecurityContext.RunAsGroup, v)
	})

	t.Run("enableHostNetwork", func(t *testing.T) {
		enabled := true
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			EnableHostNetworkingPod: &enabled,
		}))
		x := dummyExecContext(dummyTaskTemplate(), &v1.ResourceRequirements{}, nil, "", nil)
		p, _, _, err := ToK8sPodSpec(ctx, x)
		assert.NoError(t, err)
		assert.True(t, p.HostNetwork)
	})

	t.Run("explicitDisableHostNetwork", func(t *testing.T) {
		enabled := false
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			EnableHostNetworkingPod: &enabled,
		}))
		x := dummyExecContext(dummyTaskTemplate(), &v1.ResourceRequirements{}, nil, "", nil)
		p, _, _, err := ToK8sPodSpec(ctx, x)
		assert.NoError(t, err)
		assert.False(t, p.HostNetwork)
	})

	t.Run("skipSettingHostNetwork", func(t *testing.T) {
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{}))
		x := dummyExecContext(dummyTaskTemplate(), &v1.ResourceRequirements{}, nil, "", nil)
		p, _, _, err := ToK8sPodSpec(ctx, x)
		assert.NoError(t, err)
		assert.False(t, p.HostNetwork)
	})

	t.Run("disableServiceLinks", func(t *testing.T) {
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{}))
		x := dummyExecContext(dummyTaskTemplate(), &v1.ResourceRequirements{}, nil, "", nil)
		p, _, _, err := ToK8sPodSpec(ctx, x)
		assert.NoError(t, err)
		assert.NotNil(t, p.EnableServiceLinks)
		assert.False(t, *p.EnableServiceLinks)
	})

	t.Run("default-pod-dns-config", func(t *testing.T) {
		val1 := "1"
		val2 := "1"
		val3 := "3"
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			DefaultPodDNSConfig: &v1.PodDNSConfig{
				Nameservers: []string{"8.8.8.8", "8.8.4.4"},
				Options: []v1.PodDNSConfigOption{
					{
						Name:  "ndots",
						Value: &val1,
					},
					{
						Name: "single-request-reopen",
					},
					{
						Name:  "timeout",
						Value: &val2,
					},
					{
						Name:  "attempts",
						Value: &val3,
					},
				},
				Searches: []string{"ns1.svc.cluster-domain.example", "my.dns.search.suffix"},
			},
		}))

		x := dummyExecContext(dummyTaskTemplate(), &v1.ResourceRequirements{}, nil, "", nil)
		p, _, _, err := ToK8sPodSpec(ctx, x)
		assert.NoError(t, err)
		assert.NotNil(t, p.DNSConfig)
		assert.Equal(t, []string{"8.8.8.8", "8.8.4.4"}, p.DNSConfig.Nameservers)
		assert.Equal(t, "ndots", p.DNSConfig.Options[0].Name)
		assert.Equal(t, val1, *p.DNSConfig.Options[0].Value)
		assert.Equal(t, "single-request-reopen", p.DNSConfig.Options[1].Name)
		assert.Equal(t, "timeout", p.DNSConfig.Options[2].Name)
		assert.Equal(t, val2, *p.DNSConfig.Options[2].Value)
		assert.Equal(t, "attempts", p.DNSConfig.Options[3].Name)
		assert.Equal(t, val3, *p.DNSConfig.Options[3].Value)
		assert.Equal(t, []string{"ns1.svc.cluster-domain.example", "my.dns.search.suffix"}, p.DNSConfig.Searches)
	})

	t.Run("environmentVariables", func(t *testing.T) {
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			DefaultEnvVars: map[string]string{
				"foo": "bar",
			},
		}))
		x := dummyExecContext(dummyTaskTemplate(), &v1.ResourceRequirements{}, nil, "", nil)
		p, _, _, err := ToK8sPodSpec(ctx, x)
		assert.NoError(t, err)
		for _, c := range p.Containers {
			uniqueVariableNames := make(map[string]string)
			for _, envVar := range c.Env {
				if _, ok := uniqueVariableNames[envVar.Name]; ok {
					t.Errorf("duplicate environment variable %s", envVar.Name)
				}
				uniqueVariableNames[envVar.Name] = envVar.Value
			}
		}
	})

}

func TestToK8sPodContainerImage(t *testing.T) {
	t.Run("Override container image", func(t *testing.T) {
		taskContext := dummyExecContext(dummyTaskTemplate(), &v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceCPU: resource.MustParse("1024m"),
			}}, nil, "foo:latest", nil)
		p, _, _, err := ToK8sPodSpec(context.TODO(), taskContext)
		assert.NoError(t, err)
		assert.Equal(t, "foo:latest", p.Containers[0].Image)
	})
}

func TestPodTemplateOverride(t *testing.T) {
	metadata := &core.K8SObjectMetadata{
		Labels: map[string]string{
			"l": "a",
		},
		Annotations: map[string]string{
			"a": "b",
		},
	}

	podSpec := v1.PodSpec{
		Containers: []v1.Container{
			{
				Name:  "foo",
				Image: "foo:latest",
				Args:  []string{"foo", "bar"},
			},
		},
	}

	podSpecStruct, err := utils.MarshalObjToStruct(podSpec)
	assert.NoError(t, err)

	t.Run("Override pod template", func(t *testing.T) {
		taskContext := dummyExecContext(dummyTaskTemplate(), &v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceCPU: resource.MustParse("1024m"),
			}}, nil, "", &core.K8SPod{
			PrimaryContainerName: "foo",
			PodSpec:              podSpecStruct,
			Metadata:             metadata,
		})
		p, m, _, err := ToK8sPodSpec(context.TODO(), taskContext)
		assert.NoError(t, err)
		assert.Equal(t, "a", m.Labels["l"])
		assert.Equal(t, "b", m.Annotations["a"])
		assert.Equal(t, "foo:latest", p.Containers[0].Image)
		assert.Equal(t, "foo", p.Containers[0].Name)
	})
}

func TestToK8sPodExtendedResources(t *testing.T) {
	assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
		GpuDeviceNodeLabel:        "gpu-node-label",
		GpuPartitionSizeNodeLabel: "gpu-partition-size",
		GpuResourceName:           ResourceNvidiaGPU,
	}))

	fixtures := []struct {
		name                      string
		resources                 *v1.ResourceRequirements
		extendedResourcesBase     *core.ExtendedResources
		extendedResourcesOverride *core.ExtendedResources
		expectedNsr               []v1.NodeSelectorTerm
		expectedTol               []v1.Toleration
	}{
		{
			"without overrides",
			&v1.ResourceRequirements{
				Limits: v1.ResourceList{
					ResourceNvidiaGPU: resource.MustParse("1"),
				},
			},
			&core.ExtendedResources{
				GpuAccelerator: &core.GPUAccelerator{
					Device: "nvidia-tesla-t4",
				},
			},
			nil,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "gpu-node-label",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"nvidia-tesla-t4"},
						},
					},
				},
			},
			[]v1.Toleration{
				{
					Key:      "gpu-node-label",
					Value:    "nvidia-tesla-t4",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
			},
		},
		{
			"with overrides",
			&v1.ResourceRequirements{
				Limits: v1.ResourceList{
					ResourceNvidiaGPU: resource.MustParse("1"),
				},
			},
			&core.ExtendedResources{
				GpuAccelerator: &core.GPUAccelerator{
					Device: "nvidia-tesla-t4",
				},
			},
			&core.ExtendedResources{
				GpuAccelerator: &core.GPUAccelerator{
					Device: "nvidia-tesla-a100",
					PartitionSizeValue: &core.GPUAccelerator_PartitionSize{
						PartitionSize: "1g.5gb",
					},
				},
			},
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "gpu-node-label",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"nvidia-tesla-a100"},
						},
						{
							Key:      "gpu-partition-size",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"1g.5gb"},
						},
					},
				},
			},
			[]v1.Toleration{
				{
					Key:      "gpu-node-label",
					Value:    "nvidia-tesla-a100",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
				{
					Key:      "gpu-partition-size",
					Value:    "1g.5gb",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
			},
		},
	}

	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			taskTemplate := dummyTaskTemplate()
			taskTemplate.ExtendedResources = f.extendedResourcesBase
			taskContext := dummyExecContext(taskTemplate, f.resources, f.extendedResourcesOverride, "", nil)
			p, _, _, err := ToK8sPodSpec(context.TODO(), taskContext)
			assert.NoError(t, err)

			assert.EqualValues(
				t,
				f.expectedNsr,
				p.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
			)
			assert.EqualValues(
				t,
				f.expectedTol,
				p.Tolerations,
			)
		})
	}

	t.Run("partition slices label is set on objectMeta", func(t *testing.T) {
		taskTemplate := dummyTaskTemplate()
		taskTemplate.ExtendedResources = &core.ExtendedResources{
			GpuAccelerator: &core.GPUAccelerator{
				Device: "nvidia-tesla-a100",
				PartitionSizeValue: &core.GPUAccelerator_PartitionSize{
					PartitionSize: "1g.5gb",
				},
			},
		}
		taskContext := dummyExecContext(taskTemplate, &v1.ResourceRequirements{
			Limits: v1.ResourceList{
				ResourceNvidiaGPU: resource.MustParse("1"),
			},
		}, nil, "", nil)
		_, m, _, err := ToK8sPodSpec(context.TODO(), taskContext)
		assert.NoError(t, err)
		assert.Equal(t, "1", m.Labels[GpuPartitionSlicesLabel])
	})

	t.Run("partition slices label is not set without partition", func(t *testing.T) {
		taskTemplate := dummyTaskTemplate()
		taskTemplate.ExtendedResources = &core.ExtendedResources{
			GpuAccelerator: &core.GPUAccelerator{
				Device: "nvidia-tesla-t4",
			},
		}
		taskContext := dummyExecContext(taskTemplate, &v1.ResourceRequirements{
			Limits: v1.ResourceList{
				ResourceNvidiaGPU: resource.MustParse("1"),
			},
		}, nil, "", nil)
		_, m, _, err := ToK8sPodSpec(context.TODO(), taskContext)
		assert.NoError(t, err)
		assert.Empty(t, m.Labels[GpuPartitionSlicesLabel])
	})

	t.Run("partition slices label not set for invalid format", func(t *testing.T) {
		taskTemplate := dummyTaskTemplate()
		taskTemplate.ExtendedResources = &core.ExtendedResources{
			GpuAccelerator: &core.GPUAccelerator{
				Device: "nvidia-tesla-a100",
				PartitionSizeValue: &core.GPUAccelerator_PartitionSize{
					PartitionSize: "invalid",
				},
			},
		}
		taskContext := dummyExecContext(taskTemplate, &v1.ResourceRequirements{
			Limits: v1.ResourceList{
				ResourceNvidiaGPU: resource.MustParse("1"),
			},
		}, nil, "", nil)
		_, m, _, err := ToK8sPodSpec(context.TODO(), taskContext)
		assert.NoError(t, err)
		assert.Empty(t, m.Labels[GpuPartitionSlicesLabel])
	})
}

// TestToK8sPodDeviceClass validates the complete three-way merge order through ToK8sPodSpec:
// Task PodSpec > Device Class PodTemplate > Base PodTemplate
func TestToK8sPodDeviceClass(t *testing.T) {
	t.Run("device class template merge", func(t *testing.T) {
		// 1. Configure base PodTemplate in DefaultPodTemplateStore
		basePodTemplate := v1.PodTemplate{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "base-template",
				Namespace: "test-namespace",
			},
			Template: v1.PodTemplateSpec{
				Spec: v1.PodSpec{
					SchedulerName: "base-scheduler",
					DNSPolicy:     v1.DNSClusterFirst,
					Tolerations: []v1.Toleration{
						{Key: "base-tol", Operator: v1.TolerationOpExists, Effect: v1.TaintEffectNoSchedule},
					},
					NodeSelector: map[string]string{
						"base-key": "base-value",
					},
				},
			},
		}
		DefaultPodTemplateStore.Store(&basePodTemplate)

		// 2. Configure device class PodTemplate for AMAZON_NEURON
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
				"AMAZON_NEURON": {
					ResourceName: "aws.amazon.com/neuron",
					PodTemplate: &v1.PodTemplate{
						Template: v1.PodTemplateSpec{
							Spec: v1.PodSpec{
								SchedulerName:     "device-scheduler", // Overrides base
								PriorityClassName: "device-priority",
								Tolerations: []v1.Toleration{
									{Key: "device-tol", Operator: v1.TolerationOpExists, Effect: v1.TaintEffectNoSchedule},
								},
								NodeSelector: map[string]string{
									"device-key": "device-value",
								},
							},
						},
					},
				},
			},
		}))

		// 3. Configure task-level K8SPod override
		taskPodSpec := v1.PodSpec{
			PriorityClassName: "task-priority",
			Tolerations: []v1.Toleration{
				{Key: "task-tol", Operator: v1.TolerationOpExists, Effect: v1.TaintEffectNoSchedule},
			},
			NodeSelector: map[string]string{
				"task-key": "task-value",
			},
			Containers: []v1.Container{
				{
					Name: "primary-container",
				},
			},
		}
		taskPodSpecStruct, err := utils.MarshalObjToStruct(taskPodSpec)
		assert.NoError(t, err)

		taskTemplate := dummyTaskTemplate()
		taskTemplate.Metadata = &core.TaskMetadata{
			PodTemplateName: "base-template",
		}
		taskTemplate.ExtendedResources = &core.ExtendedResources{
			GpuAccelerator: &core.GPUAccelerator{
				DeviceClass: core.GPUAccelerator_AMAZON_NEURON,
			},
		}

		k8sPod := &core.K8SPod{
			PodSpec:              taskPodSpecStruct,
			PrimaryContainerName: "primary-container",
		}

		taskContext := dummyExecContext(taskTemplate, &v1.ResourceRequirements{}, nil, "", k8sPod)
		podSpec, _, _, err := ToK8sPodSpec(context.TODO(), taskContext)
		assert.NoError(t, err)

		// 4. Validate merge order: Task > Device Class > Base Template

		// Scalars: Device class scalar overrides base
		assert.Equal(t, "device-scheduler", podSpec.SchedulerName,
			"Device class SchedulerName should override base")

		// Device class scalar overridden by task
		assert.Equal(t, "task-priority", podSpec.PriorityClassName,
			"Task PriorityClassName should override device class")

		// Base scalar preserved (not in task or device class)
		assert.Equal(t, v1.DNSClusterFirst, podSpec.DNSPolicy,
			"Base DNSPolicy should be preserved")

		// Slices: All tolerations should be appended
		tolerationKeys := make([]string, 0)
		for _, tol := range podSpec.Tolerations {
			tolerationKeys = append(tolerationKeys, tol.Key)
		}
		assert.Contains(t, tolerationKeys, "base-tol",
			"Base toleration should be present")
		assert.Contains(t, tolerationKeys, "device-tol",
			"Device class toleration should be present")
		assert.Contains(t, tolerationKeys, "task-tol",
			"Task toleration should be present")

		// Maps: All node selector entries should be merged
		assert.Equal(t, "base-value", podSpec.NodeSelector["base-key"],
			"Base node selector should be present")
		assert.Equal(t, "device-value", podSpec.NodeSelector["device-key"],
			"Device class node selector should be present")
		assert.Equal(t, "task-value", podSpec.NodeSelector["task-key"],
			"Task node selector should be present")
	})
}

func TestDemystifyPending_ResourceCapacity(t *testing.T) {
	original := *config.GetK8sPluginConfig()
	t.Cleanup(func() { assert.NoError(t, config.SetK8sPluginConfig(&original)) })
	for _, test := range []struct {
		name      string
		message   string
		waited    time.Duration
		timeout   time.Duration
		wantPhase pluginsCore.Phase
	}{
		{
			name:      "temporarily busy nodes remain queued",
			message:   "0/2 nodes are available: 2 Insufficient memory.",
			waited:    time.Minute,
			wantPhase: pluginsCore.PhaseQueued,
		},
		{
			name:      "no eligible node fits and no deadline remains queued after a day",
			message:   "0/2 nodes are available: 2 Insufficient memory.",
			waited:    24 * time.Hour,
			wantPhase: pluginsCore.PhaseQueued,
		},
		{
			name:      "insufficient CPU without a deadline remains queued",
			message:   "0/2 nodes are available: 2 Insufficient cpu.",
			waited:    24 * time.Hour,
			wantPhase: pluginsCore.PhaseQueued,
		},
		{
			name:      "insufficient GPU without a deadline remains queued",
			message:   "0/2 nodes are available: 2 Insufficient nvidia.com/gpu.",
			waited:    24 * time.Hour,
			wantPhase: pluginsCore.PhaseQueued,
		},
		{
			name:      "within configured deadline remains queued",
			message:   "0/2 nodes are available: 2 Insufficient memory.",
			waited:    time.Minute,
			timeout:   time.Hour,
			wantPhase: pluginsCore.PhaseQueued,
		},
		{
			name:      "negative deadline disables scheduling timeout",
			message:   "0/2 nodes are available: 2 Insufficient memory.",
			waited:    24 * time.Hour,
			timeout:   -time.Minute,
			wantPhase: pluginsCore.PhaseQueued,
		},
		{
			name:      "exceeded scheduling deadline is system retryable",
			message:   "0/2 nodes are available: 2 Insufficient memory.",
			waited:    2 * time.Hour,
			timeout:   time.Hour,
			wantPhase: pluginsCore.PhaseRetryableFailure,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := original
			cfg.PodPendingTimeout.Duration = test.timeout
			assert.NoError(t, config.SetK8sPluginConfig(&cfg))
			status := v1.PodStatus{
				Phase: v1.PodPending,
				Conditions: []v1.PodCondition{{
					Type:               v1.PodScheduled,
					Status:             v1.ConditionFalse,
					Reason:             v1.PodReasonUnschedulable,
					Message:            test.message,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-test.waited)),
				}},
			}

			phase, err := DemystifyPending(status, pluginsCore.TaskInfo{})
			assert.NoError(t, err)
			assert.Equal(t, test.wantPhase, phase.Phase())
			if test.wantPhase.IsFailure() {
				if assert.NotNil(t, phase.Err()) {
					assert.Equal(t, "PodPendingTimeout", phase.Err().GetCode())
					assert.Equal(t, core.ExecutionError_SYSTEM, phase.Err().GetKind())
					assert.Contains(t, phase.Err().GetMessage(), test.message)
				}
			} else {
				assert.Nil(t, phase.Err())
				assert.Contains(t, phase.Reason(), test.message)
			}
		})
	}
}

func TestDemystifyPending(t *testing.T) {
	assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
		CreateContainerErrorGracePeriod: config1.Duration{
			Duration: time.Minute * 3,
		},
		CreateContainerConfigErrorGracePeriod: config1.Duration{
			Duration: time.Minute * 4,
		},
		ImagePullBackoffGracePeriod: config1.Duration{
			Duration: time.Minute * 3,
		},
		PodPendingTimeout: config1.Duration{
			Duration: 0,
		},
	}))

	t.Run("PodNotScheduled", func(t *testing.T) {
		s := v1.PodStatus{
			Phase: v1.PodPending,
			Conditions: []v1.PodCondition{
				{
					Type:   v1.PodScheduled,
					Status: v1.ConditionFalse,
				},
			},
		}
		taskStatus, err := DemystifyPending(s, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseQueued, taskStatus.Phase())
	})

	t.Run("PodUnschedulable", func(t *testing.T) {
		s := v1.PodStatus{
			Phase: v1.PodPending,
			Conditions: []v1.PodCondition{
				{
					Type:   v1.PodReasonUnschedulable,
					Status: v1.ConditionFalse,
				},
			},
		}
		taskStatus, err := DemystifyPending(s, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseQueued, taskStatus.Phase())
	})

	t.Run("PodNotScheduled", func(t *testing.T) {
		s := v1.PodStatus{
			Phase: v1.PodPending,
			Conditions: []v1.PodCondition{
				{
					Type:   v1.PodScheduled,
					Status: v1.ConditionTrue,
				},
			},
		}
		taskStatus, err := DemystifyPending(s, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseQueued, taskStatus.Phase())
	})

	t.Run("PodUnschedulable", func(t *testing.T) {
		s := v1.PodStatus{
			Phase: v1.PodPending,
			Conditions: []v1.PodCondition{
				{
					Type:   v1.PodReasonUnschedulable,
					Status: v1.ConditionUnknown,
				},
			},
		}
		taskStatus, err := DemystifyPending(s, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseQueued, taskStatus.Phase())
	})

	s := v1.PodStatus{
		Phase: v1.PodPending,
		Conditions: []v1.PodCondition{
			{
				Type:   v1.PodReady,
				Status: v1.ConditionFalse,
			},
			{
				Type:   v1.PodReasonUnschedulable,
				Status: v1.ConditionUnknown,
			},
			{
				Type:   v1.PodScheduled,
				Status: v1.ConditionTrue,
			},
		},
	}

	t.Run("ContainerCreating", func(t *testing.T) {
		s.ContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "ContainerCreating",
						Message: "this is not an error",
					},
				},
			},
		}
		taskStatus, err := DemystifyPending(s, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseInitializing, taskStatus.Phase())
	})

	t.Run("ErrImagePull", func(t *testing.T) {
		s.ContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "ErrImagePull",
						Message: "this is not an error",
					},
				},
			},
		}
		taskStatus, err := DemystifyPending(s, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseInitializing, taskStatus.Phase())
	})

	t.Run("PodInitializing", func(t *testing.T) {
		s.ContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "PodInitializing",
						Message: "this is not an error",
					},
				},
			},
		}
		taskStatus, err := DemystifyPending(s, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseInitializing, taskStatus.Phase())
	})

	t.Run("ImagePullBackOffWithinGracePeriod", func(t *testing.T) {
		s2 := *s.DeepCopy()
		s2.Conditions[0].LastTransitionTime = metav1.Now()
		s2.ContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "ImagePullBackOff",
						Message: "this is an error",
					},
				},
			},
		}
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseInitializing, taskStatus.Phase())
	})

	t.Run("ImagePullBackOffOutsideGracePeriod", func(t *testing.T) {
		s2 := *s.DeepCopy()
		s2.Conditions[0].LastTransitionTime.Time = metav1.Now().Add(-config.GetK8sPluginConfig().ImagePullBackoffGracePeriod.Duration)
		s2.ContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "ImagePullBackOff",
						Message: "this is an error",
					},
				},
			},
		}
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, taskStatus.Phase())
		assert.True(t, taskStatus.CleanupOnFailure())
	})

	t.Run("ImagePullBackOffOutsideGracePeriod_RegistryRateLimited", func(t *testing.T) {
		// HTTP 429 from the registry is a transient infrastructure failure,
		// not a user error — it should surface as a system retryable failure.
		s2 := *s.DeepCopy()
		s2.Conditions[0].LastTransitionTime.Time = metav1.Now().Add(-config.GetK8sPluginConfig().ImagePullBackoffGracePeriod.Duration)
		s2.ContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "ImagePullBackOff",
						Message: `Back-off pulling image "registry.example.com/foo:bar": ErrImagePull: failed to pull and unpack image "registry.example.com/foo:bar": failed to copy: httpReadSeeker: failed open: unexpected status code https://registry.example.com/v2/foo/blobs/sha256:abc: 429 Too Many Requests`,
					},
				},
			},
		}
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, taskStatus.Phase())
		assert.Equal(t, core.ExecutionError_SYSTEM, taskStatus.Err().Kind)
		assert.True(t, taskStatus.CleanupOnFailure())
	})

	t.Run("InvalidImageName", func(t *testing.T) {
		s.ContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "InvalidImageName",
						Message: "this is an error",
					},
				},
			},
		}
		taskStatus, err := DemystifyPending(s, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhasePermanentFailure, taskStatus.Phase())
		assert.True(t, taskStatus.CleanupOnFailure())
	})

	t.Run("RegistryUnavailable", func(t *testing.T) {
		s.ContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "RegistryUnavailable",
						Message: "this is an error",
					},
				},
			},
		}
		taskStatus, err := DemystifyPending(s, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, taskStatus.Phase())
		assert.True(t, taskStatus.CleanupOnFailure())
	})

	t.Run("RandomError", func(t *testing.T) {
		s.ContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "RandomError",
						Message: "this is an error",
					},
				},
			},
		}
		taskStatus, err := DemystifyPending(s, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, taskStatus.Phase())
		assert.True(t, taskStatus.CleanupOnFailure())
	})

	t.Run("CreateContainerConfigErrorWithinGracePeriod", func(t *testing.T) {
		s2 := *s.DeepCopy()
		s2.Conditions[0].LastTransitionTime = metav1.Now()
		s2.ContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "CreateContainerConfigError",
						Message: "this is a transient error",
					},
				},
			},
		}
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseInitializing, taskStatus.Phase())
	})

	t.Run("CreateContainerConfigErrorOutsideGracePeriod", func(t *testing.T) {
		s2 := *s.DeepCopy()
		s2.Conditions[0].LastTransitionTime.Time = metav1.Now().Add(-config.GetK8sPluginConfig().CreateContainerConfigErrorGracePeriod.Duration)
		s2.ContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "CreateContainerConfigError",
						Message: "this a permanent error",
					},
				},
			},
		}
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhasePermanentFailure, taskStatus.Phase())
		assert.True(t, taskStatus.CleanupOnFailure())
	})

	t.Run("CreateContainerErrorWithinGracePeriod", func(t *testing.T) {
		s2 := *s.DeepCopy()
		s2.Conditions[0].LastTransitionTime = metav1.Now()
		s2.ContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "CreateContainerError",
						Message: "this is a transient error",
					},
				},
			},
		}
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseInitializing, taskStatus.Phase())
	})

	t.Run("CreateContainerErrorOutsideGracePeriod", func(t *testing.T) {
		s2 := *s.DeepCopy()
		s2.Conditions[0].LastTransitionTime.Time = metav1.Now().Add(-config.GetK8sPluginConfig().CreateContainerErrorGracePeriod.Duration)
		s2.ContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "CreateContainerError",
						Message: "this a permanent error",
					},
				},
			},
		}
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhasePermanentFailure, taskStatus.Phase())
		assert.True(t, taskStatus.CleanupOnFailure())
	})

	// Init container scenarios: a stuck init container must win over the downstream
	// PodInitializing wait that K8s surfaces on the main container while init is blocked.
	mainContainerPodInitializing := []v1.ContainerStatus{
		{
			Ready: false,
			State: v1.ContainerState{
				Waiting: &v1.ContainerStateWaiting{
					Reason:  "PodInitializing",
					Message: "waiting for init containers",
				},
			},
		},
	}

	t.Run("InitContainer_ErrImagePull", func(t *testing.T) {
		s2 := *s.DeepCopy()
		s2.InitContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "ErrImagePull",
						Message: "cannot pull init image",
					},
				},
			},
		}
		s2.ContainerStatuses = mainContainerPodInitializing
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseInitializing, taskStatus.Phase())
	})

	t.Run("InitContainer_ImagePullBackOffWithinGracePeriod", func(t *testing.T) {
		s2 := *s.DeepCopy()
		s2.Conditions[0].LastTransitionTime = metav1.Now()
		s2.InitContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "ImagePullBackOff",
						Message: "Back-off pulling image \"bad-init-image\"",
					},
				},
			},
		}
		s2.ContainerStatuses = mainContainerPodInitializing
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseInitializing, taskStatus.Phase())
	})

	t.Run("InitContainer_ImagePullBackOffOutsideGracePeriod", func(t *testing.T) {
		s2 := *s.DeepCopy()
		s2.Conditions[0].LastTransitionTime.Time = metav1.Now().Add(-config.GetK8sPluginConfig().ImagePullBackoffGracePeriod.Duration)
		s2.InitContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "ImagePullBackOff",
						Message: "Back-off pulling image \"bad-init-image\"",
					},
				},
			},
		}
		s2.ContainerStatuses = mainContainerPodInitializing
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, taskStatus.Phase())
		assert.True(t, taskStatus.CleanupOnFailure())
		assert.Contains(t, taskStatus.Err().Code, "ImagePullBackOff")
		assert.Contains(t, taskStatus.Err().Message, "bad-init-image")
	})

	t.Run("InitContainer_InvalidImageName", func(t *testing.T) {
		s2 := *s.DeepCopy()
		s2.InitContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "InvalidImageName",
						Message: "couldn't parse image reference",
					},
				},
			},
		}
		s2.ContainerStatuses = mainContainerPodInitializing
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhasePermanentFailure, taskStatus.Phase())
		assert.True(t, taskStatus.CleanupOnFailure())
	})

	t.Run("InitContainer_CreateContainerConfigErrorOutsideGracePeriod", func(t *testing.T) {
		s2 := *s.DeepCopy()
		s2.Conditions[0].LastTransitionTime.Time = metav1.Now().Add(-config.GetK8sPluginConfig().CreateContainerConfigErrorGracePeriod.Duration)
		s2.InitContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "CreateContainerConfigError",
						Message: "secret \"my-secret\" not found",
					},
				},
			},
		}
		s2.ContainerStatuses = mainContainerPodInitializing
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhasePermanentFailure, taskStatus.Phase())
		assert.True(t, taskStatus.CleanupOnFailure())
	})

	t.Run("InitContainer_CreateContainerErrorOutsideGracePeriod", func(t *testing.T) {
		s2 := *s.DeepCopy()
		s2.Conditions[0].LastTransitionTime.Time = metav1.Now().Add(-config.GetK8sPluginConfig().CreateContainerErrorGracePeriod.Duration)
		s2.InitContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "CreateContainerError",
						Message: "no command specified",
					},
				},
			},
		}
		s2.ContainerStatuses = mainContainerPodInitializing
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhasePermanentFailure, taskStatus.Phase())
		assert.True(t, taskStatus.CleanupOnFailure())
	})

	t.Run("InitContainer_DefaultUnknownReason", func(t *testing.T) {
		s2 := *s.DeepCopy()
		s2.InitContainerStatuses = []v1.ContainerStatus{
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "RandomInitError",
						Message: "something went wrong in init",
					},
				},
			},
		}
		s2.ContainerStatuses = mainContainerPodInitializing
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, taskStatus.Phase())
		assert.True(t, taskStatus.CleanupOnFailure())
	})

	t.Run("InitContainer_SucceededFallsThroughToMainContainer", func(t *testing.T) {
		// When init containers have completed (State.Waiting == nil) we should fall
		// through to regular-container inspection and surface the main container's wait.
		s2 := *s.DeepCopy()
		s2.InitContainerStatuses = []v1.ContainerStatus{
			{
				Ready: true,
				State: v1.ContainerState{
					Terminated: &v1.ContainerStateTerminated{ExitCode: 0},
				},
			},
		}
		s2.ContainerStatuses = mainContainerPodInitializing
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseInitializing, taskStatus.Phase())
	})

	t.Run("InitContainer_FirstSucceededSecondFailingPicksFailing", func(t *testing.T) {
		// A prior init container succeeded; the next is stuck on ImagePullBackOff past grace.
		s2 := *s.DeepCopy()
		s2.Conditions[0].LastTransitionTime.Time = metav1.Now().Add(-config.GetK8sPluginConfig().ImagePullBackoffGracePeriod.Duration)
		s2.InitContainerStatuses = []v1.ContainerStatus{
			{
				Ready: true,
				State: v1.ContainerState{
					Terminated: &v1.ContainerStateTerminated{ExitCode: 0},
				},
			},
			{
				Ready: false,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason:  "ImagePullBackOff",
						Message: "Back-off pulling image \"second-init\"",
					},
				},
			},
		}
		s2.ContainerStatuses = mainContainerPodInitializing
		taskStatus, err := DemystifyPending(s2, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, taskStatus.Phase())
		assert.True(t, taskStatus.CleanupOnFailure())
		assert.Contains(t, taskStatus.Err().Message, "second-init")
	})
}

func TestDemystifyPendingTimeout(t *testing.T) {
	assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
		CreateContainerErrorGracePeriod: config1.Duration{
			Duration: time.Minute * 3,
		},
		ImagePullBackoffGracePeriod: config1.Duration{
			Duration: time.Minute * 3,
		},
		PodPendingTimeout: config1.Duration{
			Duration: 10,
		},
	}))

	s := v1.PodStatus{
		Phase: v1.PodPending,
		Conditions: []v1.PodCondition{
			{
				Type:   v1.PodScheduled,
				Status: v1.ConditionFalse,
			},
		},
	}
	s.Conditions[0].LastTransitionTime.Time = metav1.Now().Add(-config.GetK8sPluginConfig().PodPendingTimeout.Duration)

	t.Run("PodPendingExceedsTimeout", func(t *testing.T) {
		taskStatus, err := DemystifyPending(s, pluginsCore.TaskInfo{})
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, taskStatus.Phase())
		assert.Equal(t, "PodPendingTimeout", taskStatus.Err().Code)
		assert.Equal(t, core.ExecutionError_SYSTEM, taskStatus.Err().Kind)
		assert.True(t, taskStatus.CleanupOnFailure())
	})
}

func TestDemystifySuccess(t *testing.T) {
	t.Run("OOMKilled", func(t *testing.T) {
		phaseInfo, err := DemystifySuccess(v1.PodStatus{
			ContainerStatuses: []v1.ContainerStatus{
				{
					State: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							Reason: OOMKilled,
						},
					},
				},
			},
		}, pluginsCore.TaskInfo{})
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, "OOMKilled", phaseInfo.Err().Code)
	})

	t.Run("InitContainer OOMKilled", func(t *testing.T) {
		phaseInfo, err := DemystifySuccess(v1.PodStatus{
			InitContainerStatuses: []v1.ContainerStatus{
				{
					State: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							Reason: OOMKilled,
						},
					},
				},
			},
		}, pluginsCore.TaskInfo{})
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, "OOMKilled", phaseInfo.Err().Code)
	})

	t.Run("success", func(t *testing.T) {
		phaseInfo, err := DemystifySuccess(v1.PodStatus{}, pluginsCore.TaskInfo{})
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseSuccess, phaseInfo.Phase())
	})
}

func TestDemystifyFailure(t *testing.T) {
	ctx := context.TODO()

	// The kubelet recorded nothing before the node went away, so there is no more
	// specific code to report than the interruption itself.
	t.Run("unknown-error", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{}, pluginsCore.TaskInfo{}, "")
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, "Interrupted", phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().Kind)
	})

	t.Run("known-error", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{Reason: "hello"}, pluginsCore.TaskInfo{}, "")
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, "hello", phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_USER, phaseInfo.Err().Kind)
	})

	// The pod was torn down before the container finished, so the kubelet could not read the
	// termination log and fabricated an exit code. Attributing that to the application would
	// spend a user retry on a platform disruption.
	t.Run("unreadable termination status", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			ContainerStatuses: []v1.ContainerStatus{
				{
					State: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							Reason:   "Error",
							ExitCode: 2,
							Message:  "Error on reading termination message from logs: failed to try resolving symlinks in path \"/var/log/pods/x/0.log\": no such file or directory",
						},
					},
				},
			},
		}, pluginsCore.TaskInfo{}, "")
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, Interrupted, phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().Kind)
	})

	// The same exit code with a readable termination message is the application's own answer and
	// stays attributed to the user.
	t.Run("readable termination status with the same exit code", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			ContainerStatuses: []v1.ContainerStatus{
				{
					State: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							Reason:   "Error",
							ExitCode: 2,
							Message:  "Traceback (most recent call last): ValueError",
						},
					},
				},
			},
		}, pluginsCore.TaskInfo{}, "")
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, "Error", phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_USER, phaseInfo.Err().Kind)
	})

	t.Run("OOMKilled", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			ContainerStatuses: []v1.ContainerStatus{
				{
					State: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							Reason:   OOMKilled,
							ExitCode: 137,
						},
					},
				},
			},
		}, pluginsCore.TaskInfo{}, "")
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, "OOMKilled", phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_USER, phaseInfo.Err().Kind)
	})

	t.Run("SIGKILL non-primary container", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			ContainerStatuses: []v1.ContainerStatus{
				{
					LastTerminationState: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							Reason:   "some reason",
							ExitCode: SIGKILL,
						},
					},
					Name: "non-primary-container",
				},
			},
		}, pluginsCore.TaskInfo{}, "primary-container")
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, "Interrupted", phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_USER, phaseInfo.Err().Kind)
	})

	t.Run("SIGKILL primary container", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			ContainerStatuses: []v1.ContainerStatus{
				{
					LastTerminationState: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							Reason:   "some reason",
							ExitCode: SIGKILL,
						},
					},
					Name: "primary-container",
				},
			},
		}, pluginsCore.TaskInfo{}, "primary-container")
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, "Interrupted", phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().Kind)
	})

	// A system error keeps the status reason as its code. The reason is the only record
	// of what happened to the node, so flattening every one of them to 'Interrupted'
	// would leave the user with nothing to act on.
	t.Run("system errors keep their status reason as the code", func(t *testing.T) {
		tests := []struct {
			name     string
			status   v1.PodStatus
			wantCode string
		}{
			{
				name:     "GKE node preemption reported as Terminated",
				status:   v1.PodStatus{Message: "Test pod status message", Reason: "Terminated", ContainerStatuses: []v1.ContainerStatus{}},
				wantCode: "Terminated",
			},
			{
				name:     "GKE node preemption reported as Shutdown",
				status:   v1.PodStatus{Message: "Test pod status message", Reason: "Shutdown", ContainerStatuses: []v1.ContainerStatus{}},
				wantCode: "Shutdown",
			},
			{
				name:     "GKE node preemption reported as NodeShutdown",
				status:   v1.PodStatus{Message: "Test pod status message", Reason: "NodeShutdown", ContainerStatuses: []v1.ContainerStatus{}},
				wantCode: "NodeShutdown",
			},
			{
				name: "kubelet admission denies the pod due to a missing node label",
				status: v1.PodStatus{
					Message:           "Pod was rejected: Predicate NodeAffinity failed: node(s) didn't match Pod's node affinity/selector",
					Reason:            "NodeAffinity",
					Phase:             v1.PodFailed,
					ContainerStatuses: []v1.ContainerStatus{},
				},
				wantCode: "NodeAffinity",
			},
			{
				name: "kubelet admission denies the pod because its GPU is no longer healthy",
				status: v1.PodStatus{
					Message:           "Pod was rejected: Allocate failed due to previously allocated devices are no longer healthy; cannot allocate unhealthy devices nvidia.com/gpu, which is unexpected",
					Reason:            "UnexpectedAdmissionError",
					Phase:             v1.PodFailed,
					ContainerStatuses: []v1.ContainerStatus{},
				},
				wantCode: "UnexpectedAdmissionError",
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				phaseInfo, err := DemystifyFailure(ctx, tt.status, pluginsCore.TaskInfo{}, "")
				assert.Nil(t, err)
				assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
				assert.Equal(t, tt.wantCode, phaseInfo.Err().GetCode())
				assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().GetKind())
				assert.Equal(t, tt.status.Message, phaseInfo.Err().GetMessage())
			})
		}
	})

	t.Run("non-zero exit with no reason is a user error", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			Phase: v1.PodFailed,
			ContainerStatuses: []v1.ContainerStatus{
				{
					Name: "abc123-n0-0",
					State: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							ExitCode: 2,
						},
					},
				},
			},
		}, pluginsCore.TaskInfo{}, "")
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, ContainerFailed, phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_USER, phaseInfo.Err().Kind)
	})

	t.Run("exit 127 is still a user error", func(t *testing.T) {
		// 127 is the inclusive upper bound: a missing binary or bad entrypoint is
		// the user's failure, not the platform's.
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			Phase: v1.PodFailed,
			ContainerStatuses: []v1.ContainerStatus{
				{
					Name: "abc123-n0-0",
					State: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							Reason:   "Error",
							ExitCode: 127,
						},
					},
				},
			},
		}, pluginsCore.TaskInfo{}, "")
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, "Error", phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_USER, phaseInfo.Err().Kind)
	})

	t.Run("non-zero exit alongside a co-pilot init container", func(t *testing.T) {
		// The co-pilot runs as init containers, so it must not count towards the
		// single main container guard.
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			Phase: v1.PodFailed,
			InitContainerStatuses: []v1.ContainerStatus{
				{
					Name: "flyte-copilot-uploader",
					State: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							Reason:   "Completed",
							ExitCode: 0,
						},
					},
				},
			},
			ContainerStatuses: []v1.ContainerStatus{
				{
					Name: "abc123-n0-0",
					State: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							Reason:   "Error",
							ExitCode: 5,
						},
					},
				},
			},
		}, pluginsCore.TaskInfo{}, "")
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, "Error", phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_USER, phaseInfo.Err().Kind)
	})

	t.Run("exit above 127 stays a system error", func(t *testing.T) {
		// Anything above maxUserExitCode is 128+N, so something killed the process
		// rather than the process choosing to fail. Eviction, drain and preemption
		// send SIGTERM first (143), and those must not burn user retries.
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			Phase: v1.PodFailed,
			ContainerStatuses: []v1.ContainerStatus{
				{
					Name: "abc123-n0-0",
					State: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							Reason:   "Error",
							ExitCode: 128,
						},
					},
				},
			},
		}, pluginsCore.TaskInfo{}, "")
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, Interrupted, phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().Kind)
	})
	
	// A pod whose init container exits non-zero never starts its main container, so
	// nothing else in the status explains the failure. A user-supplied init container
	// such as a Vault agent failing on a missing secret will fail the same way on every
	// attempt: it must be charged to the user, not retried as an interruption.
	initContainerFailure := func(name string, exitCode int32, message string) v1.PodStatus {
		return v1.PodStatus{
			Phase: v1.PodFailed,
			InitContainerStatuses: []v1.ContainerStatus{
				{
					Name: name,
					State: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							Reason:   "Error",
							ExitCode: exitCode,
							Message:  message,
						},
					},
				},
			},
			ContainerStatuses: []v1.ContainerStatus{
				{
					Name: "abc123-n0-0",
					State: v1.ContainerState{
						Waiting: &v1.ContainerStateWaiting{Reason: "PodInitializing"},
					},
				},
			},
		}
	}

	t.Run("init container non-zero exit is a user error", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx, initContainerFailure("vault-agent-init", 1, ""),
			pluginsCore.TaskInfo{}, "abc123-n0-0")
		assert.Nil(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, InitContainerFailed, phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_USER, phaseInfo.Err().Kind)
		assert.Contains(t, phaseInfo.Err().Message, "[vault-agent-init] terminated with exit code (1)")
	})

	t.Run("co-pilot init container failure stays a system error", func(t *testing.T) {
		original := *config.GetK8sPluginConfig()
		t.Cleanup(func() { assert.NoError(t, config.SetK8sPluginConfig(&original)) })
		withCoPilot := original
		withCoPilot.CoPilot.NamePrefix = "flyte-copilot-"
		assert.NoError(t, config.SetK8sPluginConfig(&withCoPilot))

		phaseInfo, err := DemystifyFailure(ctx, initContainerFailure("flyte-copilot-downloader", 1, ""),
			pluginsCore.TaskInfo{}, "abc123-n0-0")
		assert.Nil(t, err)
		assert.Equal(t, Interrupted, phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().Kind)
	})

	t.Run("init container exit above 127 stays a system error", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx, initContainerFailure("vault-agent-init", 143, ""),
			pluginsCore.TaskInfo{}, "abc123-n0-0")
		assert.Nil(t, err)
		assert.Equal(t, Interrupted, phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().Kind)
	})

	t.Run("init container with synthesized exit status stays a system error", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx,
			initContainerFailure("vault-agent-init", 2, terminationMessageReadFailure),
			pluginsCore.TaskInfo{}, "abc123-n0-0")
		assert.Nil(t, err)
		assert.Equal(t, Interrupted, phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().Kind)
	})
}

func TestDemystifyPending_ReasonCode(t *testing.T) {
	// The plugin config is shared by the tests in this package, and later ones read these periods.
	assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
		CreateContainerErrorGracePeriod:       config1.Duration{Duration: 3 * time.Minute},
		CreateContainerConfigErrorGracePeriod: config1.Duration{Duration: 3 * time.Minute},
		ImagePullBackoffGracePeriod:           config1.Duration{Duration: 3 * time.Minute},
	}))

	notScheduled := func(reason string) v1.PodStatus {
		return v1.PodStatus{
			Phase: v1.PodPending,
			Conditions: []v1.PodCondition{{
				Type:    v1.PodScheduled,
				Status:  v1.ConditionFalse,
				Reason:  reason,
				Message: "0/3 nodes are available: 3 Insufficient nvidia.com/gpu.",
			}},
		}
	}
	// since is how long ago the pod stopped being ready, which the grace periods count from.
	containerWaiting := func(reason string, since time.Duration, init bool) v1.PodStatus {
		statuses := []v1.ContainerStatus{{
			State: v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: reason, Message: "detail"}},
		}}
		status := v1.PodStatus{
			Phase: v1.PodPending,
			Conditions: []v1.PodCondition{{
				Type:               v1.PodReady,
				Status:             v1.ConditionFalse,
				Reason:             "ContainersNotReady",
				LastTransitionTime: metav1.NewTime(time.Now().Add(-since)),
			}},
		}
		if init {
			status.InitContainerStatuses = statuses
		} else {
			status.ContainerStatuses = statuses
		}
		return status
	}

	// twoWaiting is a pod whose two regular containers wait for different reasons.
	twoWaiting := func(first, second string, since time.Duration) v1.PodStatus {
		status := containerWaiting(first, since, false)
		status.ContainerStatuses = append(status.ContainerStatuses, v1.ContainerStatus{
			State: v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: second, Message: "detail"}},
		})
		return status
	}

	tests := []struct {
		name      string
		status    v1.PodStatus
		wantPhase pluginsCore.Phase
		wantCode  pluginsCore.ReasonCode
	}{
		{"no node fits", notScheduled(v1.PodReasonUnschedulable), pluginsCore.PhaseQueued, pluginsCore.ReasonCodeUnschedulable},
		{"scheduling gate", notScheduled(v1.PodReasonSchedulingGated), pluginsCore.PhaseQueued, pluginsCore.ReasonCodeSchedulingGated},
		{"not scheduled for an unknown reason", notScheduled("SomethingNew"), pluginsCore.PhaseQueued, pluginsCore.ReasonCodeUnspecified},
		{"no conditions yet", v1.PodStatus{Phase: v1.PodPending}, pluginsCore.PhaseQueued, pluginsCore.ReasonCodeUnspecified},
		{"init containers running", containerWaiting("PodInitializing", 0, false), pluginsCore.PhaseInitializing, pluginsCore.ReasonCodePodInitializing},
		{"container creating", containerWaiting("ContainerCreating", 0, false), pluginsCore.PhaseInitializing, pluginsCore.ReasonCodeContainerCreating},
		{"image pull failed", containerWaiting("ErrImagePull", 0, false), pluginsCore.PhaseInitializing, pluginsCore.ReasonCodeImagePullError},
		{"image pull backing off", containerWaiting("ImagePullBackOff", 0, false), pluginsCore.PhaseInitializing, pluginsCore.ReasonCodeImagePullError},
		{"init container image pull backing off", containerWaiting("ImagePullBackOff", 0, true), pluginsCore.PhaseInitializing, pluginsCore.ReasonCodeImagePullError},
		{"container create error", containerWaiting("CreateContainerError", 0, false), pluginsCore.PhaseInitializing, pluginsCore.ReasonCodeContainerCreateError},
		{"container config error", containerWaiting("CreateContainerConfigError", 0, false), pluginsCore.PhaseInitializing, pluginsCore.ReasonCodeContainerConfigError},
		// A container that is failing to start is the pod's reason, wherever it is listed.
		{"sidecar creating, then task image pull failed", twoWaiting("ContainerCreating", "ErrImagePull", 0), pluginsCore.PhaseInitializing, pluginsCore.ReasonCodeImagePullError},
		{"task image pull failed, then sidecar creating", twoWaiting("ErrImagePull", "ContainerCreating", 0), pluginsCore.PhaseInitializing, pluginsCore.ReasonCodeImagePullError},
		{"sidecar creating, then task config error", twoWaiting("ContainerCreating", "CreateContainerConfigError", 0), pluginsCore.PhaseInitializing, pluginsCore.ReasonCodeContainerConfigError},
		{"two containers creating", twoWaiting("ContainerCreating", "ContainerCreating", 0), pluginsCore.PhaseInitializing, pluginsCore.ReasonCodeContainerCreating},
		// The first waiting container decides the phase. Behind a sidecar that is being created the
		// task keeps initializing, and the failing container stays the cause past its grace period.
		{"sidecar creating, then task image pull backing off", twoWaiting("ContainerCreating", "ImagePullBackOff", time.Minute), pluginsCore.PhaseInitializing, pluginsCore.ReasonCodeImagePullError},
		{"sidecar creating, then task image pull past its grace period", twoWaiting("ContainerCreating", "ImagePullBackOff", time.Hour), pluginsCore.PhaseInitializing, pluginsCore.ReasonCodeImagePullError},
		{"task image pull past its grace period, then sidecar creating", twoWaiting("ImagePullBackOff", "ContainerCreating", time.Hour), pluginsCore.PhaseRetryableFailure, pluginsCore.ReasonCodeUnspecified},
		// Once the wait is over the phase is a failure, which carries an error code instead.
		{"image pull past its grace period", containerWaiting("ImagePullBackOff", time.Hour, false), pluginsCore.PhaseRetryableFailure, pluginsCore.ReasonCodeUnspecified},
		{"config error past its grace period", containerWaiting("CreateContainerConfigError", time.Hour, false), pluginsCore.PhasePermanentFailure, pluginsCore.ReasonCodeUnspecified},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			phaseInfo, err := DemystifyPending(tt.status, pluginsCore.TaskInfo{})
			assert.NoError(t, err)
			assert.Equal(t, tt.wantPhase, phaseInfo.Phase())
			assert.Equal(t, tt.wantCode, phaseInfo.ReasonCode())
		})
	}
}

func TestDemystifyPending_testcases(t *testing.T) {

	tests := []struct {
		name     string
		filename string
		isErr    bool
		errCode  string
		message  string
	}{
		{"ImagePullBackOff", "imagepull-failurepod.json", false, "ContainersNotReady|ImagePullBackOff", "Grace period [3m0s] exceeded|containers with unready status: [fdf98e4ed2b524dc3bf7-get-flyte-id-task-0]|Back-off pulling image \"image\""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testFile := filepath.Join("testdata", tt.filename)
			data, err := os.ReadFile(testFile)
			assert.NoError(t, err, "failed to read file %s", testFile)
			pod := &v1.Pod{}
			if assert.NoError(t, json.Unmarshal(data, pod), "failed to unmarshal json in %s. Expected of type v1.Pod", testFile) {
				p, err := DemystifyPending(pod.Status, pluginsCore.TaskInfo{})
				if tt.isErr {
					assert.Error(t, err, "Error expected from method")
				} else {
					assert.NoError(t, err, "Error not expected")
					assert.NotNil(t, p)
					assert.Equal(t, p.Phase(), pluginsCore.PhaseRetryableFailure)
					if assert.NotNil(t, p.Err()) {
						assert.Equal(t, p.Err().Code, tt.errCode)
						assert.Equal(t, p.Err().Message, tt.message)
					}
				}
			}
		})
	}
}

func TestDeterminePrimaryContainerPhase(t *testing.T) {
	ctx := context.TODO()
	primaryContainerName := "primary"
	secondaryContainer := v1.ContainerStatus{
		Name: "secondary",
		State: v1.ContainerState{
			Terminated: &v1.ContainerStateTerminated{
				ExitCode: 0,
			},
		},
	}
	var info = &pluginsCore.TaskInfo{}
	t.Run("primary container waiting", func(t *testing.T) {
		phaseInfo := DeterminePrimaryContainerPhase(ctx, primaryContainerName, []v1.ContainerStatus{
			secondaryContainer, {
				Name: primaryContainerName,
				State: v1.ContainerState{
					Waiting: &v1.ContainerStateWaiting{
						Reason: "just dawdling",
					},
				},
			},
		}, info)
		assert.Equal(t, pluginsCore.PhaseRunning, phaseInfo.Phase())
	})
	t.Run("primary container running", func(t *testing.T) {
		phaseInfo := DeterminePrimaryContainerPhase(ctx, primaryContainerName, []v1.ContainerStatus{
			secondaryContainer, {
				Name: primaryContainerName,
				State: v1.ContainerState{
					Running: &v1.ContainerStateRunning{
						StartedAt: metav1.Now(),
					},
				},
			},
		}, info)
		assert.Equal(t, pluginsCore.PhaseRunning, phaseInfo.Phase())
	})
	t.Run("primary container failed", func(t *testing.T) {
		phaseInfo := DeterminePrimaryContainerPhase(ctx, primaryContainerName, []v1.ContainerStatus{
			secondaryContainer, {
				Name: primaryContainerName,
				State: v1.ContainerState{
					Terminated: &v1.ContainerStateTerminated{
						ExitCode: 1,
						Reason:   "foo",
						Message:  "foo failed",
					},
				},
			},
		}, info)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, "foo", phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_USER, phaseInfo.Err().Kind)
		assert.Equal(t, "\r\n[primary] terminated with exit code (1). Reason [foo]. Message: \nfoo failed.", phaseInfo.Err().Message)
	})
	t.Run("primary container failed - SIGKILL", func(t *testing.T) {
		phaseInfo := DeterminePrimaryContainerPhase(ctx, primaryContainerName, []v1.ContainerStatus{
			secondaryContainer, {
				Name: primaryContainerName,
				State: v1.ContainerState{
					Terminated: &v1.ContainerStateTerminated{
						ExitCode: 137,
						Reason:   "foo",
						Message:  "foo failed",
					},
				},
			},
		}, info)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, "foo", phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().Kind)
		assert.Equal(t, "\r\n[primary] terminated with exit code (137). Reason [foo]. Message: \nfoo failed.", phaseInfo.Err().Message)
	})
	t.Run("primary container failed - SIGKILL unsigned", func(t *testing.T) {
		phaseInfo := DeterminePrimaryContainerPhase(ctx, primaryContainerName, []v1.ContainerStatus{
			secondaryContainer, {
				Name: primaryContainerName,
				State: v1.ContainerState{
					Terminated: &v1.ContainerStateTerminated{
						ExitCode: 247,
						Reason:   "foo",
						Message:  "foo failed",
					},
				},
			},
		}, info)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, "foo", phaseInfo.Err().Code)
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().Kind)
		assert.Equal(t, "\r\n[primary] terminated with exit code (247). Reason [foo]. Message: \nfoo failed.", phaseInfo.Err().Message)
	})
	t.Run("primary container succeeded", func(t *testing.T) {
		phaseInfo := DeterminePrimaryContainerPhase(ctx, primaryContainerName, []v1.ContainerStatus{
			secondaryContainer, {
				Name: primaryContainerName,
				State: v1.ContainerState{
					Terminated: &v1.ContainerStateTerminated{
						ExitCode: 0,
					},
				},
			},
		}, info)
		assert.Equal(t, pluginsCore.PhaseSuccess, phaseInfo.Phase())
	})
	t.Run("missing primary container", func(t *testing.T) {
		phaseInfo := DeterminePrimaryContainerPhase(ctx, primaryContainerName, []v1.ContainerStatus{
			secondaryContainer,
		}, info)
		assert.Equal(t, pluginsCore.PhasePermanentFailure, phaseInfo.Phase())
		assert.Equal(t, PrimaryContainerNotFound, phaseInfo.Err().Code)
		assert.Equal(t, "Primary container [primary] not found in pod's container statuses", phaseInfo.Err().Message)
	})
	t.Run("primary container failed with OOMKilled", func(t *testing.T) {
		phaseInfo := DeterminePrimaryContainerPhase(ctx, primaryContainerName, []v1.ContainerStatus{
			secondaryContainer, {
				Name: primaryContainerName,
				State: v1.ContainerState{
					Terminated: &v1.ContainerStateTerminated{
						ExitCode: 0,
						Reason:   OOMKilled,
						Message:  "foo failed",
					},
				},
			},
		}, info)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, core.ExecutionError_USER, phaseInfo.Err().Kind)
		assert.Equal(t, OOMKilled, phaseInfo.Err().Code)
		assert.Equal(t, "\r\n[primary] terminated with exit code (0). Reason [OOMKilled]. Message: \nfoo failed.", phaseInfo.Err().Message)
	})
	t.Run("primary container failed with OOMKilled - SIGKILL", func(t *testing.T) {
		phaseInfo := DeterminePrimaryContainerPhase(ctx, primaryContainerName, []v1.ContainerStatus{
			secondaryContainer, {
				Name: primaryContainerName,
				State: v1.ContainerState{
					Terminated: &v1.ContainerStateTerminated{
						ExitCode: 137,
						Reason:   OOMKilled,
						Message:  "foo failed",
					},
				},
			},
		}, info)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, core.ExecutionError_USER, phaseInfo.Err().Kind)
		assert.Equal(t, OOMKilled, phaseInfo.Err().Code)
		assert.Equal(t, "\r\n[primary] terminated with exit code (137). Reason [OOMKilled]. Message: \nfoo failed.", phaseInfo.Err().Message)
	})
}

func TestGetPodTemplate(t *testing.T) {
	ctx := context.TODO()

	podTemplate := v1.PodTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foo",
			Namespace: "bar",
		},
	}

	t.Run("PodTemplateDoesNotExist", func(t *testing.T) {
		// initialize TaskExecutionContext
		task := &core.TaskTemplate{
			Type: "test",
		}

		taskReader := &pluginsCoreMock.TaskReader{}
		taskReader.EXPECT().Read(mock.Anything).Return(task, nil)

		tCtx := &pluginsCoreMock.TaskExecutionContext{}
		tCtx.EXPECT().TaskExecutionMetadata().Return(dummyTaskExecutionMetadata(&v1.ResourceRequirements{}, nil, "", nil))
		tCtx.EXPECT().TaskReader().Return(taskReader)

		// initialize PodTemplateStore
		store := NewPodTemplateStore()
		store.SetDefaultNamespace(podTemplate.Namespace)

		// validate base PodTemplate
		basePodTemplate, err := getBasePodTemplate(ctx, tCtx, store)
		assert.Nil(t, err)
		assert.Nil(t, basePodTemplate)
	})

	t.Run("PodTemplateFromTaskTemplateNameExists", func(t *testing.T) {
		// initialize TaskExecutionContext
		task := &core.TaskTemplate{
			Metadata: &core.TaskMetadata{
				PodTemplateName: "foo",
			},
			Type: "test",
		}

		taskReader := &pluginsCoreMock.TaskReader{}
		taskReader.EXPECT().Read(mock.Anything).Return(task, nil)

		tCtx := &pluginsCoreMock.TaskExecutionContext{}
		tCtx.EXPECT().TaskExecutionMetadata().Return(dummyTaskExecutionMetadata(&v1.ResourceRequirements{}, nil, "", nil))
		tCtx.EXPECT().TaskReader().Return(taskReader)

		// initialize PodTemplateStore
		store := NewPodTemplateStore()
		store.SetDefaultNamespace(podTemplate.Namespace)
		store.Store(&podTemplate)

		// validate base PodTemplate
		basePodTemplate, err := getBasePodTemplate(ctx, tCtx, store)
		assert.Nil(t, err)
		assert.True(t, reflect.DeepEqual(podTemplate, *basePodTemplate))
	})

	t.Run("PodTemplateFromTaskTemplateNameDoesNotExist", func(t *testing.T) {
		// initialize TaskExecutionContext
		task := &core.TaskTemplate{
			Type: "test",
			Metadata: &core.TaskMetadata{
				PodTemplateName: "foo",
			},
		}

		taskReader := &pluginsCoreMock.TaskReader{}
		taskReader.EXPECT().Read(mock.Anything).Return(task, nil)

		tCtx := &pluginsCoreMock.TaskExecutionContext{}
		tCtx.EXPECT().TaskExecutionMetadata().Return(dummyTaskExecutionMetadata(&v1.ResourceRequirements{}, nil, "", nil))
		tCtx.EXPECT().TaskReader().Return(taskReader)

		// initialize PodTemplateStore
		store := NewPodTemplateStore()
		store.SetDefaultNamespace(podTemplate.Namespace)

		// validate base PodTemplate
		basePodTemplate, err := getBasePodTemplate(ctx, tCtx, store)
		assert.NotNil(t, err)
		assert.Nil(t, basePodTemplate)
	})

	t.Run("PodTemplateFromDefaultPodTemplate", func(t *testing.T) {
		// set default PodTemplate name configuration
		assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
			DefaultPodTemplateName: "foo",
		}))

		// initialize TaskExecutionContext
		task := &core.TaskTemplate{
			Type: "test",
		}

		taskReader := &pluginsCoreMock.TaskReader{}
		taskReader.EXPECT().Read(mock.Anything).Return(task, nil)

		tCtx := &pluginsCoreMock.TaskExecutionContext{}
		tCtx.EXPECT().TaskExecutionMetadata().Return(dummyTaskExecutionMetadata(&v1.ResourceRequirements{}, nil, "", nil))
		tCtx.EXPECT().TaskReader().Return(taskReader)

		// initialize PodTemplateStore
		store := NewPodTemplateStore()
		store.SetDefaultNamespace(podTemplate.Namespace)
		store.Store(&podTemplate)

		// validate base PodTemplate
		basePodTemplate, err := getBasePodTemplate(ctx, tCtx, store)
		assert.Nil(t, err)
		assert.True(t, reflect.DeepEqual(podTemplate, *basePodTemplate))
	})
}

func TestMergeWithBasePodTemplate(t *testing.T) {
	podSpec := v1.PodSpec{
		Containers: []v1.Container{
			{
				Name: "foo",
			},
			{
				Name: "bar",
			},
		},
	}

	objectMeta := metav1.ObjectMeta{
		Labels: map[string]string{
			"fooKey": "barValue",
		},
	}

	t.Run("BasePodTemplateDoesNotExist", func(t *testing.T) {
		task := &core.TaskTemplate{
			Type: "test",
		}

		taskReader := &pluginsCoreMock.TaskReader{}
		taskReader.EXPECT().Read(mock.Anything).Return(task, nil)

		tCtx := &pluginsCoreMock.TaskExecutionContext{}
		tCtx.EXPECT().TaskExecutionMetadata().Return(dummyTaskExecutionMetadata(&v1.ResourceRequirements{}, nil, "", nil))
		tCtx.EXPECT().TaskReader().Return(taskReader)

		resultPodSpec, resultObjectMeta, err := MergeWithBasePodTemplate(context.TODO(), tCtx, &podSpec, &objectMeta, "foo", "foo-init")
		assert.Nil(t, err)
		assert.True(t, reflect.DeepEqual(podSpec, *resultPodSpec))
		assert.True(t, reflect.DeepEqual(objectMeta, *resultObjectMeta))
	})

	t.Run("BasePodTemplateExists", func(t *testing.T) {
		primaryContainerTemplate := v1.Container{
			Name:                   primaryContainerTemplateName,
			TerminationMessagePath: "/dev/primary-termination-log",
		}

		primaryInitContainerTemplate := v1.Container{
			Name:                   primaryInitContainerTemplateName,
			TerminationMessagePath: "/dev/primary-init-termination-log",
		}

		podTemplate := v1.PodTemplate{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "fooTemplate",
				Namespace: "test-namespace",
			},
			Template: v1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"fooKey": "bazValue",
						"barKey": "bazValue",
					},
				},
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						primaryContainerTemplate,
					},
					InitContainers: []v1.Container{
						primaryInitContainerTemplate,
					},
				},
			},
		}

		DefaultPodTemplateStore.Store(&podTemplate)

		task := &core.TaskTemplate{
			Metadata: &core.TaskMetadata{
				PodTemplateName: "fooTemplate",
			},
			Target: &core.TaskTemplate_Container{
				Container: &core.Container{
					Command: []string{"command"},
					Args:    []string{"{{.Input}}"},
				},
			},
			Type: "test",
		}

		taskReader := &pluginsCoreMock.TaskReader{}
		taskReader.EXPECT().Read(mock.Anything).Return(task, nil)

		tCtx := &pluginsCoreMock.TaskExecutionContext{}
		tCtx.EXPECT().TaskExecutionMetadata().Return(dummyTaskExecutionMetadata(&v1.ResourceRequirements{}, nil, "", nil))
		tCtx.EXPECT().TaskReader().Return(taskReader)

		resultPodSpec, resultObjectMeta, err := MergeWithBasePodTemplate(context.TODO(), tCtx, &podSpec, &objectMeta, "foo", "foo-init")
		assert.Nil(t, err)

		// test that template podSpec is merged
		primaryContainer := resultPodSpec.Containers[0]
		assert.Equal(t, podSpec.Containers[0].Name, primaryContainer.Name)
		assert.Equal(t, primaryContainerTemplate.TerminationMessagePath, primaryContainer.TerminationMessagePath)

		// test that template object metadata is copied
		assert.Contains(t, resultObjectMeta.Labels, "fooKey")
		assert.Equal(t, resultObjectMeta.Labels["fooKey"], "barValue")
		assert.Contains(t, resultObjectMeta.Labels, "barKey")
		assert.Equal(t, resultObjectMeta.Labels["barKey"], "bazValue")
	})
}

func TestMergeBasePodSpecsOntoTemplate(t *testing.T) {

	baseContainer1 := v1.Container{
		Name:  "task-1",
		Image: "task-image",
	}

	baseContainer2 := v1.Container{
		Name:  "task-2",
		Image: "task-image",
	}

	initContainer1 := v1.Container{
		Name:  "task-init-1",
		Image: "task-init-image",
	}

	initContainer2 := v1.Container{
		Name:  "task-init-2",
		Image: "task-init-image",
	}

	tests := []struct {
		name                     string
		templatePodSpec          *v1.PodSpec
		basePodSpec              *v1.PodSpec
		primaryContainerName     string
		primaryInitContainerName string
		expectedResult           *v1.PodSpec
		expectedError            error
	}{
		{
			name:            "nil template",
			templatePodSpec: nil,
			basePodSpec:     &v1.PodSpec{},
			expectedError:   errors.New("neither the templatePodSpec or the basePodSpec can be nil"),
		},
		{
			name:            "nil base",
			templatePodSpec: &v1.PodSpec{},
			basePodSpec:     nil,
			expectedError:   errors.New("neither the templatePodSpec or the basePodSpec can be nil"),
		},
		{
			name:            "nil template and base",
			templatePodSpec: nil,
			basePodSpec:     nil,
			expectedError:   errors.New("neither the templatePodSpec or the basePodSpec can be nil"),
		},
		{
			name: "template and base with no overlap",
			templatePodSpec: &v1.PodSpec{
				SchedulerName: "templateScheduler",
			},
			basePodSpec: &v1.PodSpec{
				ServiceAccountName: "baseServiceAccount",
			},
			expectedResult: &v1.PodSpec{
				SchedulerName:      "templateScheduler",
				ServiceAccountName: "baseServiceAccount",
			},
		},
		{
			name: "template and base with overlap",
			templatePodSpec: &v1.PodSpec{
				SchedulerName: "templateScheduler",
			},
			basePodSpec: &v1.PodSpec{
				SchedulerName:      "baseScheduler",
				ServiceAccountName: "baseServiceAccount",
			},
			expectedResult: &v1.PodSpec{
				SchedulerName:      "baseScheduler",
				ServiceAccountName: "baseServiceAccount",
			},
		},
		{
			name: "template with default containers and base with no containers",
			templatePodSpec: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:  "default",
						Image: "default-image",
					},
				},
				InitContainers: []v1.Container{
					{
						Name:  "default-init",
						Image: "default-init-image",
					},
				},
			},
			basePodSpec: &v1.PodSpec{
				SchedulerName: "baseScheduler",
			},
			expectedResult: &v1.PodSpec{
				SchedulerName: "baseScheduler",
			},
		},
		{
			name:            "template with no default containers and base containers",
			templatePodSpec: &v1.PodSpec{},
			basePodSpec: &v1.PodSpec{
				Containers:     []v1.Container{baseContainer1},
				InitContainers: []v1.Container{initContainer1},
				SchedulerName:  "baseScheduler",
			},
			expectedResult: &v1.PodSpec{
				Containers:     []v1.Container{baseContainer1},
				InitContainers: []v1.Container{initContainer1},
				SchedulerName:  "baseScheduler",
			},
		},
		{
			name: "template and base with matching containers",
			templatePodSpec: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:                   "task-1",
						Image:                  "default-task-image",
						TerminationMessagePath: "/dev/template-termination-log",
					},
				},
				InitContainers: []v1.Container{
					{
						Name:                   "task-init-1",
						Image:                  "default-task-init-image",
						TerminationMessagePath: "/dev/template-init-termination-log",
					},
				},
			},
			primaryContainerName:     "task-1",
			primaryInitContainerName: "task-init-1",
			basePodSpec: &v1.PodSpec{
				Containers:     []v1.Container{baseContainer1},
				InitContainers: []v1.Container{initContainer1},
				SchedulerName:  "baseScheduler",
			},
			expectedResult: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:                   "task-1",
						Image:                  "task-image",
						TerminationMessagePath: "/dev/template-termination-log",
					},
				},
				InitContainers: []v1.Container{
					{
						Name:                   "task-init-1",
						Image:                  "task-init-image",
						TerminationMessagePath: "/dev/template-init-termination-log",
					},
				},
				SchedulerName: "baseScheduler",
			},
		},
		{
			name: "template and base with no matching containers",
			templatePodSpec: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:                   "not-matching",
						Image:                  "default-task-image",
						TerminationMessagePath: "/dev/template-termination-log",
					},
				},
				InitContainers: []v1.Container{
					{
						Name:                   "not-matching-init",
						Image:                  "default-task-init-image",
						TerminationMessagePath: "/dev/template-init-termination-log",
					},
				},
			},
			basePodSpec: &v1.PodSpec{
				Containers:     []v1.Container{baseContainer1},
				InitContainers: []v1.Container{initContainer1},
				SchedulerName:  "baseScheduler",
			},
			expectedResult: &v1.PodSpec{
				Containers:     []v1.Container{baseContainer1},
				InitContainers: []v1.Container{initContainer1},
				SchedulerName:  "baseScheduler",
			},
		},
		{
			name: "template with default containers and base with containers",
			templatePodSpec: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:                   "default",
						Image:                  "default-task-image",
						TerminationMessagePath: "/dev/template-termination-log",
					},
				},
				InitContainers: []v1.Container{
					{
						Name:                   "default-init",
						Image:                  "default-task-init-image",
						TerminationMessagePath: "/dev/template-init-termination-log",
					},
				},
			},
			basePodSpec: &v1.PodSpec{
				Containers:     []v1.Container{baseContainer1, baseContainer2},
				InitContainers: []v1.Container{initContainer1, initContainer2},
				SchedulerName:  "baseScheduler",
			},
			expectedResult: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:                   "task-1",
						Image:                  "task-image",
						TerminationMessagePath: "/dev/template-termination-log",
					},
					{
						Name:                   "task-2",
						Image:                  "task-image",
						TerminationMessagePath: "/dev/template-termination-log",
					},
				},
				InitContainers: []v1.Container{
					{
						Name:                   "task-init-1",
						Image:                  "task-init-image",
						TerminationMessagePath: "/dev/template-init-termination-log",
					},
					{
						Name:                   "task-init-2",
						Image:                  "task-init-image",
						TerminationMessagePath: "/dev/template-init-termination-log",
					},
				},
				SchedulerName: "baseScheduler",
			},
		},
		{
			name: "template with primary containers and base with containers",
			templatePodSpec: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:                   "primary",
						Image:                  "default-task-image",
						TerminationMessagePath: "/dev/template-termination-log",
					},
				},
				InitContainers: []v1.Container{
					{
						Name:                   "primary-init",
						Image:                  "default-task-init-image",
						TerminationMessagePath: "/dev/template-init-termination-log",
					},
				},
			},
			basePodSpec: &v1.PodSpec{
				Containers:     []v1.Container{baseContainer1, baseContainer2},
				InitContainers: []v1.Container{initContainer1, initContainer2},
				SchedulerName:  "baseScheduler",
			},
			expectedResult: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:                   "task-1",
						Image:                  "task-image",
						TerminationMessagePath: "/dev/template-termination-log",
					},
					baseContainer2,
				},
				InitContainers: []v1.Container{
					{
						Name:                   "task-init-1",
						Image:                  "task-init-image",
						TerminationMessagePath: "/dev/template-init-termination-log",
					},
					initContainer2,
				},
				SchedulerName: "baseScheduler",
			},
			primaryContainerName:     "task-1",
			primaryInitContainerName: "task-init-1",
		},
		{
			name: "primary container template with volume mounts does not duplicate when base container is also named primary",
			templatePodSpec: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:  "primary",
						Image: "default-task-image",
						VolumeMounts: []v1.VolumeMount{
							{Name: "shared-data", MountPath: "/mnt/shared"},
							{Name: "scratch", MountPath: "/mnt/scratch"},
						},
					},
				},
				InitContainers: []v1.Container{
					{
						Name:  "primary-init",
						Image: "default-init-image",
						VolumeMounts: []v1.VolumeMount{
							{Name: "init-data", MountPath: "/mnt/init"},
						},
					},
				},
				Volumes: []v1.Volume{
					{Name: "shared-data", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}},
					{Name: "scratch", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}},
					{Name: "init-data", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}},
				},
			},
			basePodSpec: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:  "primary",
						Image: "task-image",
						VolumeMounts: []v1.VolumeMount{
							{Name: "shared-data1", MountPath: "/mnt/shared1"},
							{Name: "scratch1", MountPath: "/mnt/scratch1"},
						},
					},
				},
				InitContainers: []v1.Container{
					{
						Name:  "primary-init",
						Image: "task-init-image",
						VolumeMounts: []v1.VolumeMount{
							{Name: "init-data1", MountPath: "/mnt/init1"},
						},
					},
				},
				Volumes: []v1.Volume{
					{Name: "shared-data1", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}},
					{Name: "scratch1", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}},
					{Name: "init-data1", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}},
				},
			},
			primaryContainerName:     "primary",
			primaryInitContainerName: "primary-init",
			expectedResult: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:  "primary",
						Image: "task-image",
						VolumeMounts: []v1.VolumeMount{
							{Name: "shared-data", MountPath: "/mnt/shared"},
							{Name: "scratch", MountPath: "/mnt/scratch"},
							{Name: "shared-data1", MountPath: "/mnt/shared1"},
							{Name: "scratch1", MountPath: "/mnt/scratch1"},
						},
					},
				},
				InitContainers: []v1.Container{
					{
						Name:  "primary-init",
						Image: "task-init-image",
						VolumeMounts: []v1.VolumeMount{
							{Name: "init-data", MountPath: "/mnt/init"},
							{Name: "init-data1", MountPath: "/mnt/init1"},
						},
					},
				},
				Volumes: []v1.Volume{
					{Name: "shared-data", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}},
					{Name: "scratch", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}},
					{Name: "init-data", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}},
					{Name: "shared-data1", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}},
					{Name: "scratch1", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}},
					{Name: "init-data1", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, mergeErr := MergeBasePodSpecOntoTemplate(tt.templatePodSpec, tt.basePodSpec, tt.primaryContainerName, tt.primaryInitContainerName)
			assert.Equal(t, tt.expectedResult, result)
			assert.Equal(t, tt.expectedError, mergeErr)
		})
	}
}

func TestMergeOverlayPodSpecOntoBase(t *testing.T) {

	tests := []struct {
		name           string
		basePodSpec    *v1.PodSpec
		overlayPodSpec *v1.PodSpec
		expectedResult *v1.PodSpec
		expectedError  error
	}{
		{
			name:           "nil overlay",
			basePodSpec:    &v1.PodSpec{},
			overlayPodSpec: nil,
			expectedError:  errors.New("neither the basePodSpec or the overlayPodSpec can be nil"),
		},
		{
			name:           "nil base",
			basePodSpec:    nil,
			overlayPodSpec: &v1.PodSpec{},
			expectedError:  errors.New("neither the basePodSpec or the overlayPodSpec can be nil"),
		},
		{
			name:           "nil base and overlay",
			basePodSpec:    nil,
			overlayPodSpec: nil,
			expectedError:  errors.New("neither the basePodSpec or the overlayPodSpec can be nil"),
		},
		{
			name: "base and overlay no overlap",
			basePodSpec: &v1.PodSpec{
				SchedulerName: "baseScheduler",
			},
			overlayPodSpec: &v1.PodSpec{
				ServiceAccountName: "overlayServiceAccount",
			},
			expectedResult: &v1.PodSpec{
				SchedulerName:      "baseScheduler",
				ServiceAccountName: "overlayServiceAccount",
			},
		},
		{
			name: "template and base with overlap",
			basePodSpec: &v1.PodSpec{
				SchedulerName: "baseScheduler",
			},
			overlayPodSpec: &v1.PodSpec{
				SchedulerName:      "overlayScheduler",
				ServiceAccountName: "overlayServiceAccount",
			},
			expectedResult: &v1.PodSpec{
				SchedulerName:      "overlayScheduler",
				ServiceAccountName: "overlayServiceAccount",
			},
		},
		{
			name: "template and base with matching containers",
			basePodSpec: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:  "task-1",
						Image: "task-image",
					},
				},
				InitContainers: []v1.Container{
					{
						Name:  "task-init-1",
						Image: "task-init-image",
					},
				},
			},
			overlayPodSpec: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:  "task-1",
						Image: "overlay-image",
					},
				},
				InitContainers: []v1.Container{
					{
						Name:  "task-init-1",
						Image: "overlay-init-image",
					},
				},
			},
			expectedResult: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:  "task-1",
						Image: "overlay-image",
					},
				},
				InitContainers: []v1.Container{
					{
						Name:  "task-init-1",
						Image: "overlay-init-image",
					},
				},
			},
		},
		{
			name: "base and overlay with no matching containers",
			basePodSpec: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:  "task-1",
						Image: "task-image",
					},
				},
				InitContainers: []v1.Container{
					{
						Name:  "task-init-1",
						Image: "task-init-image",
					},
				},
			},
			overlayPodSpec: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:  "overlay-1",
						Image: "overlay-image",
					},
				},
				InitContainers: []v1.Container{
					{
						Name:  "overlay-init-1",
						Image: "overlay-init-image",
					},
				},
			},
			expectedResult: &v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:  "task-1",
						Image: "task-image",
					},
				},
				InitContainers: []v1.Container{
					{
						Name:  "task-init-1",
						Image: "task-init-image",
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, mergeErr := MergeOverlayPodSpecOntoBase(tt.basePodSpec, tt.overlayPodSpec)
			assert.Equal(t, tt.expectedResult, result)
			assert.Equal(t, tt.expectedError, mergeErr)
		})
	}
}

func TestAddFlyteCustomizationsToContainer_SetConsoleUrl(t *testing.T) {
	tests := []struct {
		name              string
		includeConsoleURL bool
		consoleURL        string
		expectedEnvVar    *v1.EnvVar
	}{
		{
			name:              "do not include console url and console url is not set",
			includeConsoleURL: false,
			consoleURL:        "",
			expectedEnvVar:    nil,
		},
		{
			name:              "include console url but console url is not set",
			includeConsoleURL: false,
			consoleURL:        "",
			expectedEnvVar:    nil,
		},
		{
			name:              "do not include console url but console url is set",
			includeConsoleURL: false,
			consoleURL:        "gopher://flyte:65535/console",
			expectedEnvVar:    nil,
		},
		{
			name:              "include console url and console url is set",
			includeConsoleURL: true,
			consoleURL:        "gopher://flyte:65535/console",
			expectedEnvVar: &v1.EnvVar{
				Name:  flyteExecutionURL,
				Value: "gopher://flyte:65535/console/projects/p2/domains/d2/executions/n2/nodeId/unique_node_id/nodes",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			container := &v1.Container{
				Command: []string{
					"{{ .Input }}",
				},
				Args: []string{
					"{{ .OutputPrefix }}",
				},
			}
			templateParameters := getTemplateParametersForTest(&v1.ResourceRequirements{}, &v1.ResourceRequirements{}, tt.includeConsoleURL, tt.consoleURL)
			err := AddFlyteCustomizationsToContainer(context.TODO(), templateParameters, ResourceCustomizationModeAssignResources, container, nil)
			assert.NoError(t, err)
			if tt.expectedEnvVar == nil {
				// Confirm that there is no env var FLYTE_EXECUTION_URL set
				for _, envVar := range container.Env {
					assert.NotEqual(t, "FLYTE_EXECUTION_URL", envVar.Name)
				}
			}
			if tt.expectedEnvVar != nil {
				// Assert that the env var FLYTE_EXECUTION_URL is set if its value is non-nil
				for _, envVar := range container.Env {
					if envVar.Name == tt.expectedEnvVar.Name {
						assert.Equal(t, tt.expectedEnvVar.Value, envVar.Value)
						return
					}
				}
				t.Fail()
			}
		})
	}
}

func TestAddTolerationsForExtendedResources(t *testing.T) {
	gpuResourceName := v1.ResourceName("nvidia.com/gpu")
	addTolerationResourceName := v1.ResourceName("foo/bar")
	noTolerationResourceName := v1.ResourceName("foo/baz")
	assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
		GpuResourceName: gpuResourceName,
		AddTolerationsForExtendedResources: []string{
			gpuResourceName.String(),
			addTolerationResourceName.String(),
		},
	}))

	podSpec := &v1.PodSpec{
		Containers: []v1.Container{
			{
				Resources: v1.ResourceRequirements{
					Requests: v1.ResourceList{
						gpuResourceName:           resource.MustParse("1"),
						addTolerationResourceName: resource.MustParse("1"),
						noTolerationResourceName:  resource.MustParse("1"),
					},
				},
			},
		},
		Tolerations: []v1.Toleration{
			{
				Key:      "foo",
				Operator: v1.TolerationOpExists,
				Effect:   v1.TaintEffectNoSchedule,
			},
		},
	}

	podSpec = AddTolerationsForExtendedResources(podSpec)
	fmt.Printf("%v\n", podSpec.Tolerations)
	assert.Equal(t, 3, len(podSpec.Tolerations))
	assert.Equal(t, addTolerationResourceName.String(), podSpec.Tolerations[1].Key)
	assert.Equal(t, v1.TolerationOpExists, podSpec.Tolerations[1].Operator)
	assert.Equal(t, v1.TaintEffectNoSchedule, podSpec.Tolerations[1].Effect)
	assert.Equal(t, gpuResourceName.String(), podSpec.Tolerations[2].Key)
	assert.Equal(t, v1.TolerationOpExists, podSpec.Tolerations[2].Operator)
	assert.Equal(t, v1.TaintEffectNoSchedule, podSpec.Tolerations[2].Effect)

	podSpec = &v1.PodSpec{
		InitContainers: []v1.Container{
			{
				Resources: v1.ResourceRequirements{
					Requests: v1.ResourceList{
						gpuResourceName:           resource.MustParse("1"),
						addTolerationResourceName: resource.MustParse("1"),
						noTolerationResourceName:  resource.MustParse("1"),
					},
				},
			},
		},
		Tolerations: []v1.Toleration{
			{
				Key:      "foo",
				Operator: v1.TolerationOpExists,
				Effect:   v1.TaintEffectNoSchedule,
			},
		},
	}

	podSpec = AddTolerationsForExtendedResources(podSpec)
	assert.Equal(t, 3, len(podSpec.Tolerations))
	assert.Equal(t, addTolerationResourceName.String(), podSpec.Tolerations[1].Key)
	assert.Equal(t, v1.TolerationOpExists, podSpec.Tolerations[1].Operator)
	assert.Equal(t, v1.TaintEffectNoSchedule, podSpec.Tolerations[1].Effect)
	assert.Equal(t, gpuResourceName.String(), podSpec.Tolerations[2].Key)
	assert.Equal(t, v1.TolerationOpExists, podSpec.Tolerations[2].Operator)
	assert.Equal(t, v1.TaintEffectNoSchedule, podSpec.Tolerations[2].Effect)

	podSpec = &v1.PodSpec{
		Containers: []v1.Container{
			{
				Resources: v1.ResourceRequirements{
					Requests: v1.ResourceList{
						gpuResourceName:           resource.MustParse("1"),
						addTolerationResourceName: resource.MustParse("1"),
						noTolerationResourceName:  resource.MustParse("1"),
					},
				},
			},
		},
		Tolerations: []v1.Toleration{
			{
				Key:      "foo",
				Operator: v1.TolerationOpExists,
				Effect:   v1.TaintEffectNoSchedule,
			},
			{
				Key:      gpuResourceName.String(),
				Operator: v1.TolerationOpExists,
				Effect:   v1.TaintEffectNoSchedule,
			},
		},
	}

	podSpec = AddTolerationsForExtendedResources(podSpec)
	assert.Equal(t, 3, len(podSpec.Tolerations))
	assert.Equal(t, gpuResourceName.String(), podSpec.Tolerations[1].Key)
	assert.Equal(t, v1.TolerationOpExists, podSpec.Tolerations[1].Operator)
	assert.Equal(t, v1.TaintEffectNoSchedule, podSpec.Tolerations[1].Effect)
	assert.Equal(t, addTolerationResourceName.String(), podSpec.Tolerations[2].Key)
	assert.Equal(t, v1.TolerationOpExists, podSpec.Tolerations[2].Operator)
	assert.Equal(t, v1.TaintEffectNoSchedule, podSpec.Tolerations[2].Effect)
}

func TestApplyExtendedResourcesOverridesSharedMemory(t *testing.T) {
	SharedMemory := &core.ExtendedResources{
		SharedMemory: &core.SharedMemory{
			MountName: "flyte-shared-memory",
			MountPath: "/dev/shm",
		},
	}

	newSharedMemory := &core.ExtendedResources{
		SharedMemory: &core.SharedMemory{
			MountName: "flyte-shared-memory-v2",
			MountPath: "/dev/shm",
		},
	}

	t.Run("base is nil", func(t *testing.T) {
		final := ApplyExtendedResourcesOverrides(nil, SharedMemory)
		assert.EqualValues(
			t,
			SharedMemory.GetSharedMemory(),
			final.GetSharedMemory(),
		)
	})

	t.Run("overrides is nil", func(t *testing.T) {
		final := ApplyExtendedResourcesOverrides(SharedMemory, nil)
		assert.EqualValues(
			t,
			SharedMemory.GetSharedMemory(),
			final.GetSharedMemory(),
		)
	})

	t.Run("merging", func(t *testing.T) {
		final := ApplyExtendedResourcesOverrides(SharedMemory, newSharedMemory)
		assert.EqualValues(
			t,
			newSharedMemory.GetSharedMemory(),
			final.GetSharedMemory(),
		)
	})
}

func TestApplySharedMemoryErrors(t *testing.T) {

	type test struct {
		name                 string
		podSpec              *v1.PodSpec
		primaryContainerName string
		sharedVolume         *core.SharedMemory
		errorMsg             string
	}

	tests := []test{
		{
			name:                 "No mount name",
			podSpec:              nil,
			primaryContainerName: "primary",
			sharedVolume:         &core.SharedMemory{MountPath: "/dev/shm"},
			errorMsg:             "mount name is not set",
		},
		{
			name:                 "No mount path name",
			podSpec:              nil,
			primaryContainerName: "primary",
			sharedVolume:         &core.SharedMemory{MountName: "flyte-shared-memory"},
			errorMsg:             "mount path is not set",
		},
		{
			name: "No primary container",
			podSpec: &v1.PodSpec{
				Containers: []v1.Container{{
					Name: "secondary",
				}},
			},
			primaryContainerName: "primary",
			sharedVolume:         &core.SharedMemory{MountName: "flyte-shared-memory", MountPath: "/dev/shm"},
			errorMsg:             "Unable to find primary container",
		},

		{
			name: "Volume already exists in spec",
			podSpec: &v1.PodSpec{
				Containers: []v1.Container{{
					Name: "primary",
				}},
				Volumes: []v1.Volume{{
					Name: "flyte-shared-memory",
				}},
			},
			primaryContainerName: "primary",
			sharedVolume:         &core.SharedMemory{MountName: "flyte-shared-memory", MountPath: "/dev/shm"},
			errorMsg:             "A volume is already named flyte-shared-memory in pod spec",
		},
		{
			name: "Volume already in container",
			podSpec: &v1.PodSpec{
				Containers: []v1.Container{{
					Name: "primary",
					VolumeMounts: []v1.VolumeMount{{
						Name:      "flyte-shared-memory",
						MountPath: "/dev/shm",
					}},
				}},
			},
			primaryContainerName: "primary",
			sharedVolume:         &core.SharedMemory{MountName: "flyte-shared-memory", MountPath: "/dev/shm"},
			errorMsg:             "A volume is already named flyte-shared-memory in container",
		},
		{
			name: "Mount path already in container",
			podSpec: &v1.PodSpec{
				Containers: []v1.Container{{
					Name: "primary",
					VolumeMounts: []v1.VolumeMount{{
						Name:      "flyte-shared-memory-v2",
						MountPath: "/dev/shm",
					}},
				}},
			},
			primaryContainerName: "primary",
			sharedVolume:         &core.SharedMemory{MountName: "flyte-shared-memory", MountPath: "/dev/shm"},
			errorMsg:             "/dev/shm is already mounted in container",
		},
		{
			name: "Mount path already in container",
			podSpec: &v1.PodSpec{
				Containers: []v1.Container{{
					Name: "primary",
				}},
			},
			primaryContainerName: "primary",
			sharedVolume:         &core.SharedMemory{MountName: "flyte-shared-memory", MountPath: "/dev/shm", SizeLimit: "bad-name"},
			errorMsg:             "Unable to parse size limit: bad-name",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := ApplySharedMemory(test.podSpec, test.primaryContainerName, test.sharedVolume)
			assert.Errorf(t, err, test.errorMsg)
		})
	}
}

func TestApplySharedMemory(t *testing.T) {

	type test struct {
		name                 string
		podSpec              *v1.PodSpec
		primaryContainerName string
		sharedVolume         *core.SharedMemory
	}

	tests := []test{
		{
			name: "No size limit works",
			podSpec: &v1.PodSpec{
				Containers: []v1.Container{{
					Name: "primary",
				}},
			},
			primaryContainerName: "primary",
			sharedVolume:         &core.SharedMemory{MountName: "flyte-shared-memory", MountPath: "/dev/shm"},
		},
		{
			name: "With size limits works",
			podSpec: &v1.PodSpec{
				Containers: []v1.Container{{
					Name: "primary",
				}},
			},
			primaryContainerName: "primary",
			sharedVolume:         &core.SharedMemory{MountName: "flyte-shared-memory", MountPath: "/dev/shm", SizeLimit: "2Gi"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := ApplySharedMemory(test.podSpec, test.primaryContainerName, test.sharedVolume)
			assert.NoError(t, err)

			assert.Len(t, test.podSpec.Volumes, 1)
			assert.Len(t, test.podSpec.Containers[0].VolumeMounts, 1)

			assert.Equal(
				t,
				test.podSpec.Containers[0].VolumeMounts[0],
				v1.VolumeMount{
					Name:      test.sharedVolume.GetMountName(),
					MountPath: test.sharedVolume.GetMountPath(),
				},
			)

			var quantity resource.Quantity
			if test.sharedVolume.GetSizeLimit() != "" {
				quantity, err = resource.ParseQuantity(test.sharedVolume.GetSizeLimit())
				assert.NoError(t, err)
			}

			assert.Equal(
				t,
				test.podSpec.Volumes[0],
				v1.Volume{
					Name: test.sharedVolume.GetMountName(),
					VolumeSource: v1.VolumeSource{
						EmptyDir: &v1.EmptyDirVolumeSource{Medium: v1.StorageMediumMemory, SizeLimit: &quantity},
					},
				},
			)

		})
	}
}
func TestApplyPodSpecMutators(t *testing.T) {
	previous := podSpecMutators.mutators
	defer func() { podSpecMutators.mutators = previous }()

	t.Run("mutators applied in registration order", func(t *testing.T) {
		podSpecMutators.mutators = nil
		RegisterPodSpecMutator(func(spec *v1.PodSpec, primaryContainerName string) error {
			spec.NodeSelector = map[string]string{"first": primaryContainerName}
			return nil
		})
		RegisterPodSpecMutator(func(spec *v1.PodSpec, primaryContainerName string) error {
			spec.NodeSelector["second"] = primaryContainerName
			return nil
		})
		spec := &v1.PodSpec{}

		assert.NoError(t, applyPodSpecMutators(spec, "primary"))
		assert.Equal(t, map[string]string{"first": "primary", "second": "primary"}, spec.NodeSelector)
	})

	t.Run("mutator error propagates", func(t *testing.T) {
		podSpecMutators.mutators = nil
		RegisterPodSpecMutator(func(spec *v1.PodSpec, primaryContainerName string) error {
			return fmt.Errorf("mutator failure")
		})

		assert.ErrorContains(t, applyPodSpecMutators(&v1.PodSpec{}, "primary"), "mutator failure")
	})

	t.Run("applied by pod construction", func(t *testing.T) {
		podSpecMutators.mutators = nil
		RegisterPodSpecMutator(func(spec *v1.PodSpec, primaryContainerName string) error {
			spec.NodeSelector = map[string]string{"mutated-for": primaryContainerName}
			return nil
		})
		x := dummyExecContext(dummyTaskTemplate(), &v1.ResourceRequirements{}, nil, "", nil)

		p, _, primaryContainerName, err := ToK8sPodSpec(context.TODO(), x)

		assert.NoError(t, err)
		assert.Equal(t, map[string]string{"mutated-for": primaryContainerName}, p.NodeSelector)
	})
}

// A pod an external controller such as Kueue stopped says so on its TerminationTarget
// condition, and that verdict outranks whatever the container exit codes would have said.
func TestDemystifyFailureExternalTermination(t *testing.T) {
	ctx := context.TODO()
	const kueueMessage = "Preempted to accommodate a workload (UID: 1234, JobUID: 5678) due to prioritization in the ClusterQueue"
	preempted := v1.PodCondition{
		Type:    TerminationTargetCondition,
		Status:  v1.ConditionTrue,
		Reason:  "WorkloadEvictedDueToPreempted",
		Message: kueueMessage,
	}
	sigkilled := v1.ContainerStatus{
		Name: "primary",
		State: v1.ContainerState{
			Terminated: &v1.ContainerStateTerminated{Reason: "Error", ExitCode: SIGKILL},
		},
	}

	t.Run("the controller's reason is the code and its message the explanation", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			Conditions:        []v1.PodCondition{preempted},
			ContainerStatuses: []v1.ContainerStatus{sigkilled},
		}, pluginsCore.TaskInfo{}, "primary")
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().GetKind())
		assert.Equal(t, "WorkloadEvictedDueToPreempted", phaseInfo.Err().GetCode())
		assert.Contains(t, phaseInfo.Err().GetMessage(), "Pod was terminated by an external controller: "+kueueMessage)
		// The exit code still adds detail below the controller's explanation.
		assert.Contains(t, phaseInfo.Err().GetMessage(), "[primary] terminated with exit code (137)")
	})

	t.Run("an OOM kill does not rename the failure either", func(t *testing.T) {
		oomKilled := sigkilled
		oomKilled.State.Terminated = &v1.ContainerStateTerminated{Reason: OOMKilled, ExitCode: SIGKILL}
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			Conditions:        []v1.PodCondition{preempted},
			ContainerStatuses: []v1.ContainerStatus{oomKilled},
		}, pluginsCore.TaskInfo{}, "primary")
		assert.NoError(t, err)
		assert.Equal(t, "WorkloadEvictedDueToPreempted", phaseInfo.Err().GetCode())
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().GetKind())
		assert.Contains(t, phaseInfo.Err().GetMessage(), "Reason [OOMKilled]")
	})

	t.Run("a condition that is not true is ignored", func(t *testing.T) {
		notTrue := preempted
		notTrue.Status = v1.ConditionFalse
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			Conditions:        []v1.PodCondition{notTrue},
			ContainerStatuses: []v1.ContainerStatus{sigkilled},
		}, pluginsCore.TaskInfo{}, "primary")
		assert.NoError(t, err)
		assert.Equal(t, Interrupted, phaseInfo.Err().GetCode())
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().GetKind())
	})

	t.Run("a scheduler preemption is reported the same way", func(t *testing.T) {
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			Conditions: []v1.PodCondition{{
				Type:    v1.DisruptionTarget,
				Status:  v1.ConditionTrue,
				Reason:  v1.PodReasonPreemptionByScheduler,
				Message: "Pod flyte/p was preempted by higher priority workload flyte/q",
			}},
			ContainerStatuses: []v1.ContainerStatus{{
				Name: "primary",
				State: v1.ContainerState{
					Terminated: &v1.ContainerStateTerminated{Reason: "Error", ExitCode: 143},
				},
			}},
		}, pluginsCore.TaskInfo{}, "primary")
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phaseInfo.Phase())
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().GetKind())
		assert.Equal(t, v1.PodReasonPreemptionByScheduler, phaseInfo.Err().GetCode())
		assert.Contains(t, phaseInfo.Err().GetMessage(), "preempted by higher priority workload flyte/q")
	})

	t.Run("a reasonless condition still names the condition", func(t *testing.T) {
		bare := v1.PodCondition{Type: TerminationTargetCondition, Status: v1.ConditionTrue}
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			Conditions: []v1.PodCondition{bare},
		}, pluginsCore.TaskInfo{}, "")
		assert.NoError(t, err)
		assert.Equal(t, "TerminationTarget", phaseInfo.Err().GetCode())
		assert.Equal(t, "Pod was terminated by an external controller", phaseInfo.Err().GetMessage())
		assert.Equal(t, core.ExecutionError_SYSTEM, phaseInfo.Err().GetKind())
	})

	t.Run("a disruption stamped after the pod had failed keeps the exit-code verdict", func(t *testing.T) {
		finishedAt := metav1.NewTime(time.Date(2026, 10, 13, 10, 0, 0, 0, time.UTC))
		phaseInfo, err := DemystifyFailure(ctx, v1.PodStatus{
			Conditions: []v1.PodCondition{{
				Type:               v1.DisruptionTarget,
				Status:             v1.ConditionTrue,
				Reason:             "EvictionByEvictionAPI",
				Message:            "Eviction API: evicting",
				LastTransitionTime: metav1.NewTime(finishedAt.Add(time.Minute)),
			}},
			ContainerStatuses: []v1.ContainerStatus{{
				Name: "primary",
				State: v1.ContainerState{
					Terminated: &v1.ContainerStateTerminated{Reason: "Error", ExitCode: 1, FinishedAt: finishedAt},
				},
			}},
		}, pluginsCore.TaskInfo{}, "primary")
		assert.NoError(t, err)
		assert.Equal(t, core.ExecutionError_USER, phaseInfo.Err().GetKind())
		assert.Equal(t, "Error", phaseInfo.Err().GetCode())
	})
}

func TestGetTerminationTarget(t *testing.T) {
	assert.Nil(t, GetTerminationTarget(v1.PodStatus{}, "primary"))
	assert.Nil(t, GetTerminationTarget(v1.PodStatus{Conditions: []v1.PodCondition{
		{Type: v1.PodScheduled, Status: v1.ConditionTrue},
		{Type: TerminationTargetCondition, Status: v1.ConditionFalse, Reason: "NotAdmitted"},
	}}, "primary"))

	got := GetTerminationTarget(v1.PodStatus{Conditions: []v1.PodCondition{
		{Type: v1.PodReady, Status: v1.ConditionFalse},
		{Type: TerminationTargetCondition, Status: v1.ConditionTrue, Reason: "StoppedByKueue", Message: "Workload is deleted"},
	}}, "primary")
	if assert.NotNil(t, got) {
		assert.Equal(t, "StoppedByKueue", got.Reason)
		assert.Equal(t, "Workload is deleted", got.Message)
	}
	assert.Equal(t, "StoppedByKueue", ExternalTerminationCode(got))

	preempted := GetTerminationTarget(v1.PodStatus{Conditions: []v1.PodCondition{
		{Type: v1.DisruptionTarget, Status: v1.ConditionTrue, Reason: v1.PodReasonPreemptionByScheduler},
	}}, "primary")
	if assert.NotNil(t, preempted) {
		assert.Equal(t, v1.PodReasonPreemptionByScheduler, ExternalTerminationCode(preempted))
	}
	// A node-pressure eviction can be the task's own doing, so it is not treated as one.
	assert.Nil(t, GetTerminationTarget(v1.PodStatus{Conditions: []v1.PodCondition{
		{Type: v1.DisruptionTarget, Status: v1.ConditionTrue, Reason: v1.PodReasonTerminationByKubelet},
	}}, "primary"))
	assert.Equal(t, "Pod was terminated by an external controller: Workload is deleted", ExternalTerminationMessage(got))
	assert.Equal(t, "Pod was terminated by an external controller (NotAdmitted)",
		ExternalTerminationMessage(&v1.PodCondition{Reason: "NotAdmitted"}))
}

// migMixedConfig configures the NVIDIA device class the way a cluster running the device plugin
// with migStrategy=mixed would, using partitionResourceName as the per-partition template. The
// previous config comes back when the test ends, since other tests reload only part of it.
func migMixedConfig(t *testing.T, partitionResourceName string) {
	prev := *config.GetK8sPluginConfig()
	t.Cleanup(func() { assert.NoError(t, config.SetK8sPluginConfig(&prev)) })
	assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
		GpuResourceName: ResourceNvidiaGPU,
		AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
			core.GPUAccelerator_NVIDIA_GPU.String(): {
				ResourceName:           ResourceNvidiaGPU,
				DeviceNodeLabel:        "gpu-device",
				PartitionSizeNodeLabel: "gpu-partition-size",
				PartitionResourceName:  partitionResourceName,
			},
		},
		ResourceTolerations: map[v1.ResourceName][]v1.Toleration{
			ResourceNvidiaGPU: {{Key: "flyte/gpu", Value: "dedicated", Operator: v1.TolerationOpEqual, Effect: v1.TaintEffectNoSchedule}},
		},
		AddTolerationsForExtendedResources: []string{ResourceNvidiaGPU},
	}))
}

func TestToK8sPodSpecMIGMixedStrategy(t *testing.T) {
	const migResource = v1.ResourceName("nvidia.com/mig-1g.5gb")
	gpuTol := v1.Toleration{Key: "flyte/gpu", Value: "dedicated", Operator: v1.TolerationOpEqual, Effect: v1.TaintEffectNoSchedule}
	deviceTol := v1.Toleration{Key: "gpu-device", Value: "nvidia-tesla-a100", Operator: v1.TolerationOpEqual, Effect: v1.TaintEffectNoSchedule}
	extendedTol := v1.Toleration{Key: ResourceNvidiaGPU, Operator: v1.TolerationOpExists, Effect: v1.TaintEffectNoSchedule}
	partitionTol := v1.Toleration{Key: "gpu-partition-size", Value: "1g.5gb", Operator: v1.TolerationOpEqual, Effect: v1.TaintEffectNoSchedule}
	deviceNsr := v1.NodeSelectorRequirement{Key: "gpu-device", Operator: v1.NodeSelectorOpIn, Values: []string{"nvidia-tesla-a100"}}
	partitionNsr := v1.NodeSelectorRequirement{Key: "gpu-partition-size", Operator: v1.NodeSelectorOpIn, Values: []string{"1g.5gb"}}

	partitioned := &core.GPUAccelerator{
		Device:             "nvidia-tesla-a100",
		PartitionSizeValue: &core.GPUAccelerator_PartitionSize{PartitionSize: "1g.5gb"},
	}
	unpartitioned := &core.GPUAccelerator{Device: "nvidia-tesla-a100"}

	build := func(t *testing.T, accelerator *core.GPUAccelerator, gpuName v1.ResourceName) (*v1.PodSpec, *metav1.ObjectMeta) {
		taskTemplate := dummyTaskTemplate()
		taskTemplate.ExtendedResources = &core.ExtendedResources{GpuAccelerator: accelerator}
		taskContext := dummyExecContext(taskTemplate, &v1.ResourceRequirements{
			Requests: v1.ResourceList{gpuName: resource.MustParse("2")},
			Limits:   v1.ResourceList{gpuName: resource.MustParse("2")},
		}, nil, "", nil)
		p, m, _, err := ToK8sPodSpec(context.TODO(), taskContext)
		assert.NoError(t, err)
		return p, m
	}

	for _, gpuName := range []v1.ResourceName{resourceGPU, ResourceNvidiaGPU} {
		t.Run(fmt.Sprintf("template with partition requests the MIG resource (%s)", gpuName), func(t *testing.T) {
			migMixedConfig(t, "nvidia.com/mig-{partition}")
			p, m := build(t, partitioned, gpuName)

			res := p.Containers[0].Resources
			assert.Equal(t, resource.MustParse("2"), res.Requests[migResource])
			assert.Equal(t, resource.MustParse("2"), res.Limits[migResource])
			assert.NotContains(t, res.Requests, v1.ResourceName(ResourceNvidiaGPU))
			assert.NotContains(t, res.Limits, v1.ResourceName(ResourceNvidiaGPU))
			assert.NotContains(t, res.Limits, v1.ResourceName(resourceGPU))

			assert.Equal(t,
				[]v1.NodeSelectorTerm{{MatchExpressions: []v1.NodeSelectorRequirement{deviceNsr}}},
				p.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms)
			assert.ElementsMatch(t, []v1.Toleration{gpuTol, deviceTol, extendedTol}, p.Tolerations)
			assert.Equal(t, "1", m.Labels[GpuPartitionSlicesLabel])
		})
	}

	t.Run("no template keeps the partition size affinity", func(t *testing.T) {
		migMixedConfig(t, "")
		p, _ := build(t, partitioned, resourceGPU)

		res := p.Containers[0].Resources
		assert.Equal(t, resource.MustParse("2"), res.Limits[ResourceNvidiaGPU])
		assert.NotContains(t, res.Limits, migResource)
		assert.Equal(t,
			[]v1.NodeSelectorTerm{{MatchExpressions: []v1.NodeSelectorRequirement{deviceNsr, partitionNsr}}},
			p.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms)
		assert.ElementsMatch(t, []v1.Toleration{gpuTol, deviceTol, partitionTol, extendedTol}, p.Tolerations)
	})

	t.Run("template without partition requests whole GPUs", func(t *testing.T) {
		migMixedConfig(t, "nvidia.com/mig-{partition}")
		p, _ := build(t, unpartitioned, resourceGPU)

		res := p.Containers[0].Resources
		assert.Equal(t, resource.MustParse("2"), res.Limits[ResourceNvidiaGPU])
		assert.Len(t, res.Limits, 3)
		assert.Equal(t,
			[]v1.NodeSelectorTerm{{MatchExpressions: []v1.NodeSelectorRequirement{deviceNsr}}},
			p.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms)
		assert.ElementsMatch(t, []v1.Toleration{gpuTol, deviceTol, extendedTol}, p.Tolerations)
	})

	t.Run("template with explicit unpartitioned keeps the unpartitioned affinity", func(t *testing.T) {
		migMixedConfig(t, "nvidia.com/mig-{partition}")
		p, _ := build(t, &core.GPUAccelerator{
			Device:             "nvidia-tesla-a100",
			PartitionSizeValue: &core.GPUAccelerator_Unpartitioned{Unpartitioned: true},
		}, resourceGPU)

		assert.Equal(t, resource.MustParse("2"), p.Containers[0].Resources.Limits[ResourceNvidiaGPU])
		assert.Equal(t,
			[]v1.NodeSelectorTerm{{MatchExpressions: []v1.NodeSelectorRequirement{
				deviceNsr,
				{Key: "gpu-partition-size", Operator: v1.NodeSelectorOpDoesNotExist},
			}}},
			p.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms)
	})

	// PodTemplates merge after the task's resources are customized, so a template that gives
	// the primary container whole GPUs must not leave them next to the MIG resource.
	eightGPUs := v1.ResourceList{ResourceNvidiaGPU: resource.MustParse("8")}
	gpuTemplateSpec := v1.PodSpec{Containers: []v1.Container{{
		Name:      "primary",
		Resources: v1.ResourceRequirements{Requests: eightGPUs, Limits: eightGPUs},
	}}}
	templates := map[string]func(t *testing.T, taskTemplate *core.TaskTemplate){
		"device class": func(t *testing.T, _ *core.TaskTemplate) {
			cfg := config.GetK8sPluginConfig()
			deviceClass := cfg.AcceleratorDeviceClasses[core.GPUAccelerator_NVIDIA_GPU.String()]
			deviceClass.PodTemplate = &v1.PodTemplate{Template: v1.PodTemplateSpec{Spec: *gpuTemplateSpec.DeepCopy()}}
			cfg.AcceleratorDeviceClasses[core.GPUAccelerator_NVIDIA_GPU.String()] = deviceClass
		},
		"base": func(t *testing.T, taskTemplate *core.TaskTemplate) {
			podTemplate := &v1.PodTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "mig-base", Namespace: "test-namespace"},
				Template:   v1.PodTemplateSpec{Spec: *gpuTemplateSpec.DeepCopy()},
			}
			DefaultPodTemplateStore.Store(podTemplate)
			t.Cleanup(func() { DefaultPodTemplateStore.Delete(podTemplate) })
			taskTemplate.Metadata = &core.TaskMetadata{PodTemplateName: "mig-base"}
		},
	}
	for templateKind, applyTemplate := range templates {
		for _, tc := range []struct {
			name      string
			requested v1.ResourceList
			want      string
		}{
			{"task GPUs replace the template GPUs", v1.ResourceList{resourceGPU: resource.MustParse("2")}, "2"},
			{"template GPUs become partitions", v1.ResourceList{}, "8"},
		} {
			t.Run(fmt.Sprintf("%s pod template: %s", templateKind, tc.name), func(t *testing.T) {
				migMixedConfig(t, "nvidia.com/mig-{partition}")
				taskTemplate := dummyTaskTemplate()
				taskTemplate.ExtendedResources = &core.ExtendedResources{GpuAccelerator: partitioned}
				applyTemplate(t, taskTemplate)
				taskContext := dummyExecContext(taskTemplate, &v1.ResourceRequirements{
					Requests: tc.requested.DeepCopy(),
					Limits:   tc.requested.DeepCopy(),
				}, nil, "", nil)
				p, _, _, err := ToK8sPodSpec(context.TODO(), taskContext)
				assert.NoError(t, err)

				res := p.Containers[0].Resources
				assert.Equal(t, resource.MustParse(tc.want), res.Requests[migResource])
				assert.Equal(t, resource.MustParse(tc.want), res.Limits[migResource])
				assert.NotContains(t, res.Requests, v1.ResourceName(ResourceNvidiaGPU))
				assert.NotContains(t, res.Limits, v1.ResourceName(ResourceNvidiaGPU))
			})
		}
	}
}

// A DisruptionTarget only explains a failure the disruption caused: one stamped after the primary
// container had already finished came too late to be the cause.
func TestGetTerminationTargetDisruptionTiming(t *testing.T) {
	finishedAt := time.Date(2026, 10, 13, 10, 0, 0, 0, time.UTC)
	status := func(stampedAt time.Time, containers ...v1.ContainerStatus) v1.PodStatus {
		return v1.PodStatus{
			Conditions: []v1.PodCondition{{
				Type:               v1.DisruptionTarget,
				Status:             v1.ConditionTrue,
				Reason:             "EvictionByEvictionAPI",
				LastTransitionTime: metav1.NewTime(stampedAt),
			}},
			ContainerStatuses: containers,
		}
	}
	finished := func(name string) v1.ContainerStatus {
		return v1.ContainerStatus{Name: name, State: v1.ContainerState{
			Terminated: &v1.ContainerStateTerminated{ExitCode: 1, FinishedAt: metav1.NewTime(finishedAt)},
		}}
	}
	running := v1.ContainerStatus{Name: "primary", State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}}
	later := finishedAt.Add(time.Minute)

	assert.Nil(t, GetTerminationTarget(status(later, finished("primary")), "primary"),
		"stamped after the primary container finished")
	assert.NotNil(t, GetTerminationTarget(status(finishedAt.Add(-time.Second), finished("primary")), "primary"),
		"stamped before the primary container finished")
	assert.NotNil(t, GetTerminationTarget(status(finishedAt, finished("primary")), "primary"),
		"stamped within the same second: timestamps cannot tell them apart")
	assert.NotNil(t, GetTerminationTarget(status(later, running), "primary"),
		"the primary container is still running")
	assert.NotNil(t, GetTerminationTarget(status(later, finished("sidecar")), "primary"),
		"only the primary container's exit counts")
	assert.NotNil(t, GetTerminationTarget(status(time.Time{}, finished("primary")), "primary"),
		"no stamp time to compare")

	// Kueue's TerminationTarget is not subject to the timing check.
	kueue := status(later, finished("primary"))
	kueue.Conditions[0].Type = TerminationTargetCondition
	assert.NotNil(t, GetTerminationTarget(kueue, "primary"))
}

// A volume or mount that both specs define is kept once, from the spec merged
// on top; appending both would give the pod duplicate volume names and mount
// paths, which the API server rejects.
func TestMergeOverlayPodSpecOntoBase_ZeroValuedPointers(t *testing.T) {
	yes, no := true, false
	base := &v1.PodSpec{
		EnableServiceLinks: &yes,
		SecurityContext:    &v1.PodSecurityContext{RunAsNonRoot: &yes},
		Containers:         []v1.Container{{Name: "main", SecurityContext: &v1.SecurityContext{Privileged: &yes, ReadOnlyRootFilesystem: &yes}}},
	}
	merged, err := MergeOverlayPodSpecOntoBase(base, &v1.PodSpec{
		EnableServiceLinks: &no,
		Containers:         []v1.Container{{Name: "main", SecurityContext: &v1.SecurityContext{Privileged: &no}}},
	})
	assert.NoError(t, err)
	assert.False(t, *merged.EnableServiceLinks)
	assert.False(t, *merged.Containers[0].SecurityContext.Privileged)
	assert.True(t, *merged.Containers[0].SecurityContext.ReadOnlyRootFilesystem, "unset in the overlay")
	assert.True(t, *merged.SecurityContext.RunAsNonRoot, "unset in the overlay")
	assert.True(t, *base.EnableServiceLinks, "the base is not modified")
}

// A container the overlay and the base both have must stay valid, and run what the overlay says, for every
// container and init container.
func TestMergeOverlayPodSpecOntoBase_ConflictingContainerFields(t *testing.T) {
	storage := func(size string) v1.ResourceList {
		return v1.ResourceList{v1.ResourceEphemeralStorage: resource.MustParse(size)}
	}
	httpGet := v1.ProbeHandler{HTTPGet: &v1.HTTPGetAction{Path: "/ready", Port: intstr.FromInt32(80)}}
	exec := v1.ProbeHandler{Exec: &v1.ExecAction{Command: []string{"check"}}}
	localhostProfile := "platform.json"
	base := v1.Container{
		Name:           "shared",
		Command:        []string{"platform"},
		Args:           []string{"--platform"},
		Resources:      v1.ResourceRequirements{Requests: storage("1Gi"), Limits: storage("2Gi")},
		ReadinessProbe: &v1.Probe{ProbeHandler: httpGet, PeriodSeconds: 7},
		LivenessProbe:  &v1.Probe{ProbeHandler: httpGet},
		Lifecycle:      &v1.Lifecycle{PreStop: &v1.LifecycleHandler{HTTPGet: httpGet.HTTPGet}},
		SecurityContext: &v1.SecurityContext{SeccompProfile: &v1.SeccompProfile{
			Type: v1.SeccompProfileTypeLocalhost, LocalhostProfile: &localhostProfile,
		}},
	}
	overlay := v1.Container{
		Name:            "shared",
		Command:         []string{"custom"},
		Args:            []string{"--custom"},
		Resources:       v1.ResourceRequirements{Requests: storage("9Gi")},
		ReadinessProbe:  &v1.Probe{ProbeHandler: exec},
		Lifecycle:       &v1.Lifecycle{PreStop: &v1.LifecycleHandler{Exec: exec.Exec}},
		SecurityContext: &v1.SecurityContext{SeccompProfile: &v1.SeccompProfile{Type: v1.SeccompProfileTypeRuntimeDefault}},
	}

	merged, err := MergeOverlayPodSpecOntoBase(
		&v1.PodSpec{Containers: []v1.Container{{Name: "main"}, base}, InitContainers: []v1.Container{base}},
		&v1.PodSpec{Containers: []v1.Container{overlay}, InitContainers: []v1.Container{overlay}},
	)
	require.NoError(t, err)
	require.Len(t, merged.Containers, 2)
	require.Len(t, merged.InitContainers, 1)
	for _, c := range []v1.Container{merged.Containers[1], merged.InitContainers[0]} {
		assert.Equal(t, overlay.Command, c.Command)
		assert.Equal(t, overlay.Args, c.Args)
		assert.Equal(t, "9Gi", c.Resources.Limits.StorageEphemeral().String())
		assert.Equal(t, &v1.Probe{ProbeHandler: exec, PeriodSeconds: 7}, c.ReadinessProbe)
		assert.Equal(t, base.LivenessProbe, c.LivenessProbe, "unset in the overlay")
		assert.Equal(t, overlay.Lifecycle, c.Lifecycle)
		assert.Equal(t, overlay.SecurityContext, c.SecurityContext)
	}
}

func TestMergeOverlayPodSpecOntoBase_EmptyCommandAndArgs(t *testing.T) {
	base := v1.Container{Name: "shared", Command: []string{"platform"}, Args: []string{"--platform"}}
	for name, tc := range map[string]struct {
		overlay       string
		command, args []string
	}{
		"omitted keeps the inherited values": {`{"name": "shared"}`, base.Command, base.Args},
		"empty command":                      {`{"name": "shared", "command": []}`, nil, base.Args},
		"empty args":                         {`{"name": "shared", "args": []}`, base.Command, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var overlay v1.Container
			require.NoError(t, json.Unmarshal([]byte(tc.overlay), &overlay))
			merged, err := MergeOverlayPodSpecOntoBase(
				&v1.PodSpec{Containers: []v1.Container{base}, InitContainers: []v1.Container{base}},
				&v1.PodSpec{Containers: []v1.Container{overlay}, InitContainers: []v1.Container{overlay}},
			)
			require.NoError(t, err)
			for _, c := range []v1.Container{merged.Containers[0], merged.InitContainers[0]} {
				assert.Equal(t, tc.command, c.Command)
				assert.Equal(t, tc.args, c.Args)
			}
		})
	}
}

func TestMergeOverlayPodSpecOntoBase_NamedPorts(t *testing.T) {
	base := v1.Container{Name: "shared", Ports: []v1.ContainerPort{
		{Name: "metrics", ContainerPort: 9090}, {Name: "http", ContainerPort: 80}, {ContainerPort: 7000},
	}}
	overlay := v1.Container{Name: "shared", Ports: []v1.ContainerPort{
		{Name: "metrics", ContainerPort: 9191}, {ContainerPort: 7001},
	}}
	merged, err := MergeOverlayPodSpecOntoBase(
		&v1.PodSpec{Containers: []v1.Container{base}, InitContainers: []v1.Container{base}},
		&v1.PodSpec{Containers: []v1.Container{overlay}, InitContainers: []v1.Container{overlay}},
	)
	require.NoError(t, err)
	want := []v1.ContainerPort{
		{Name: "http", ContainerPort: 80}, {ContainerPort: 7000}, {Name: "metrics", ContainerPort: 9191}, {ContainerPort: 7001},
	}
	assert.Equal(t, want, merged.Containers[0].Ports)
	assert.Equal(t, want, merged.InitContainers[0].Ports)
}

func TestMergeOverlayPodSpecOntoBase_TopologySpreadConstraints(t *testing.T) {
	constraint := func(key string, when v1.UnsatisfiableConstraintAction, maxSkew int32) v1.TopologySpreadConstraint {
		return v1.TopologySpreadConstraint{TopologyKey: key, WhenUnsatisfiable: when, MaxSkew: maxSkew}
	}
	merged, err := MergeOverlayPodSpecOntoBase(
		&v1.PodSpec{TopologySpreadConstraints: []v1.TopologySpreadConstraint{
			constraint("zone", v1.DoNotSchedule, 1), constraint("host", v1.ScheduleAnyway, 1),
		}},
		&v1.PodSpec{TopologySpreadConstraints: []v1.TopologySpreadConstraint{
			constraint("zone", v1.DoNotSchedule, 2), constraint("host", v1.DoNotSchedule, 2),
		}},
	)
	require.NoError(t, err)
	assert.Equal(t, []v1.TopologySpreadConstraint{
		constraint("host", v1.ScheduleAnyway, 1), constraint("zone", v1.DoNotSchedule, 2), constraint("host", v1.DoNotSchedule, 2),
	}, merged.TopologySpreadConstraints)
}

func TestReconcileOverlayResources(t *testing.T) {
	const (
		storage   = v1.ResourceEphemeralStorage
		gpu       = v1.ResourceName("nvidia.com/gpu")
		hugepages = v1.ResourceName("hugepages-2Mi")
	)
	list := func(name v1.ResourceName, quantity string) v1.ResourceList {
		if quantity == "" {
			return nil
		}
		return v1.ResourceList{name: resource.MustParse(quantity)}
	}
	for name, tc := range map[string]struct {
		resource                                               v1.ResourceName
		mergedRequest, mergedLimit, customRequest, customLimit string
		request, limit                                         string
	}{
		"custom request raises inherited limit":     {storage, "9Gi", "2Gi", "9Gi", "", "9Gi", "9Gi"},
		"custom limit lowers inherited request":     {storage, "4Gi", "2Gi", "", "2Gi", "2Gi", "2Gi"},
		"compatible values are kept":                {storage, "1Gi", "2Gi", "1Gi", "", "1Gi", "2Gi"},
		"a conflict set by the user is not ours":    {storage, "9Gi", "2Gi", "9Gi", "2Gi", "9Gi", "2Gi"},
		"custom gpu limit raises inherited request": {gpu, "1", "2", "", "2", "2", "2"},
		"custom gpu request lowers inherited limit": {gpu, "1", "2", "1", "", "1", "1"},
		"custom hugepages limit raises request":     {hugepages, "2Mi", "4Mi", "", "4Mi", "4Mi", "4Mi"},
	} {
		t.Run(name, func(t *testing.T) {
			merged := v1.ResourceRequirements{Requests: list(tc.resource, tc.mergedRequest), Limits: list(tc.resource, tc.mergedLimit)}
			reconcileOverlayResources(&merged, v1.ResourceRequirements{Requests: list(tc.resource, tc.customRequest), Limits: list(tc.resource, tc.customLimit)})
			request, limit := merged.Requests[tc.resource], merged.Limits[tc.resource]
			assert.Equal(t, tc.request, request.String())
			assert.Equal(t, tc.limit, limit.String())
		})
	}
}

func TestMergePodSpecs_KeepOneVolumePerNameAndMountPerPath(t *testing.T) {
	tokenVolume := func(audience string) v1.Volume {
		return v1.Volume{Name: "token", VolumeSource: v1.VolumeSource{Projected: &v1.ProjectedVolumeSource{
			Sources: []v1.VolumeProjection{{ServiceAccountToken: &v1.ServiceAccountTokenProjection{Audience: audience, Path: "token"}}},
		}}}
	}
	mount := v1.VolumeMount{Name: "token", MountPath: "/var/run/token", ReadOnly: true}
	shared := v1.Volume{Name: "shared", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}}

	t.Run("base onto template", func(t *testing.T) {
		template := &v1.PodSpec{
			Volumes:    []v1.Volume{tokenVolume("from-template"), shared},
			Containers: []v1.Container{{Name: defaultContainerTemplateName, VolumeMounts: []v1.VolumeMount{mount}}},
		}
		base := &v1.PodSpec{
			Volumes:    []v1.Volume{tokenVolume("from-base")},
			Containers: []v1.Container{{Name: "main", VolumeMounts: []v1.VolumeMount{mount}}},
		}
		merged, err := MergeBasePodSpecOntoTemplate(template, base, "main", "")
		assert.NoError(t, err)
		assert.Equal(t, []v1.Volume{shared, tokenVolume("from-base")}, merged.Volumes)
		assert.Equal(t, []v1.VolumeMount{mount}, merged.Containers[0].VolumeMounts)
	})

	t.Run("overlay onto base", func(t *testing.T) {
		base := &v1.PodSpec{
			Volumes:    []v1.Volume{tokenVolume("from-base")},
			Containers: []v1.Container{{Name: "main", VolumeMounts: []v1.VolumeMount{mount}}},
		}
		overlay := &v1.PodSpec{
			Volumes:    []v1.Volume{tokenVolume("from-overlay")},
			Containers: []v1.Container{{Name: "main", VolumeMounts: []v1.VolumeMount{mount}}},
		}
		merged, err := MergeOverlayPodSpecOntoBase(base, overlay)
		assert.NoError(t, err)
		assert.Equal(t, []v1.Volume{tokenVolume("from-overlay")}, merged.Volumes)
		assert.Equal(t, []v1.VolumeMount{mount}, merged.Containers[0].VolumeMounts)
	})

	t.Run("no duplicates: unchanged", func(t *testing.T) {
		vols := []v1.Volume{tokenVolume("a"), shared}
		assert.Equal(t, vols, keepLast(vols, func(v v1.Volume) string { return v.Name }))
	})
}
