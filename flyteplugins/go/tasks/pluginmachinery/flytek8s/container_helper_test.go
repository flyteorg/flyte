package flytek8s

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core/mocks"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core/template"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
	mocks2 "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/io/mocks"
	"github.com/flyteorg/flyte/v2/flytestdlib/storage"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

var zeroQuantity = resource.MustParse("0")

func TestAssignResource(t *testing.T) {
	t.Run("Leave valid requests and limits unchanged", func(t *testing.T) {
		res := AdjustOrDefaultResource(
			resource.MustParse("1"), resource.MustParse("2"),
			resource.MustParse("10"), resource.MustParse("20"), true)
		assert.True(t, res.Request.Equal(resource.MustParse("1")))
		assert.True(t, res.Limit.Equal(resource.MustParse("2")))
	})
	t.Run("Assign unset Request from Limit", func(t *testing.T) {
		res := AdjustOrDefaultResource(
			zeroQuantity, resource.MustParse("2"),
			resource.MustParse("10"), resource.MustParse("20"), true)
		assert.True(t, res.Request.Equal(resource.MustParse("2")))
		assert.True(t, res.Limit.Equal(resource.MustParse("2")))
	})
	t.Run("Assign unset Limit from Request", func(t *testing.T) {
		res := AdjustOrDefaultResource(
			resource.MustParse("2"), zeroQuantity,
			resource.MustParse("10"), resource.MustParse("20"), true)
		assert.Equal(t, resource.MustParse("2"), res.Request)
		assert.Equal(t, resource.MustParse("2"), res.Limit)
	})
	t.Run("Assign from platform defaults", func(t *testing.T) {
		res := AdjustOrDefaultResource(
			zeroQuantity, zeroQuantity,
			resource.MustParse("10"), resource.MustParse("20"), true)
		assert.Equal(t, resource.MustParse("10"), res.Request)
		assert.Equal(t, resource.MustParse("10"), res.Limit)
	})
	t.Run("Adjust Limit when Request > Limit", func(t *testing.T) {
		res := AdjustOrDefaultResource(
			resource.MustParse("10"), resource.MustParse("2"),
			resource.MustParse("10"), resource.MustParse("20"), true)
		assert.Equal(t, resource.MustParse("2"), res.Request)
		assert.Equal(t, resource.MustParse("2"), res.Limit)
	})
	t.Run("Adjust Limit > platformLimit", func(t *testing.T) {
		res := AdjustOrDefaultResource(
			resource.MustParse("1"), resource.MustParse("40"),
			resource.MustParse("10"), resource.MustParse("20"), true)
		assert.True(t, res.Request.Equal(resource.MustParse("1")))
		assert.True(t, res.Limit.Equal(resource.MustParse("20")))
	})
	t.Run("Adjust Request, Limit > platformLimit", func(t *testing.T) {
		res := AdjustOrDefaultResource(
			resource.MustParse("40"), resource.MustParse("50"),
			resource.MustParse("10"), resource.MustParse("20"), true)
		assert.True(t, res.Request.Equal(resource.MustParse("20")))
		assert.True(t, res.Limit.Equal(resource.MustParse("20")))
	})
}

func TestValidateResource(t *testing.T) {
	platformLimit := resource.MustParse("5")
	t.Run("adjust when Request > Limit", func(t *testing.T) {
		res := ensureResourceRange(resource.MustParse("4"), resource.MustParse("3"), platformLimit)
		assert.True(t, res.Request.Equal(resource.MustParse("3")))
		assert.True(t, res.Limit.Equal(resource.MustParse("3")))
	})
	t.Run("adjust when Request > platformLimit", func(t *testing.T) {
		res := ensureResourceRange(resource.MustParse("6"), platformLimit, platformLimit)
		assert.True(t, res.Request.Equal(platformLimit))
		assert.True(t, res.Limit.Equal(platformLimit))
	})
	t.Run("adjust when Limit > platformLimit", func(t *testing.T) {
		res := ensureResourceRange(resource.MustParse("4"), resource.MustParse("6"), platformLimit)
		assert.True(t, res.Request.Equal(resource.MustParse("4")))
		assert.True(t, res.Limit.Equal(platformLimit))
	})
	t.Run("nothing to do", func(t *testing.T) {
		res := ensureResourceRange(resource.MustParse("1"), resource.MustParse("2"), platformLimit)
		assert.True(t, res.Request.Equal(resource.MustParse("1")))
		assert.True(t, res.Limit.Equal(resource.MustParse("2")))
	})
}

func TestApplyResourceOverrides_OverrideCpu(t *testing.T) {
	platformRequirements := v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU: resource.MustParse("3"),
		},
		Limits: v1.ResourceList{
			v1.ResourceCPU: resource.MustParse("10"),
		},
	}
	cpuRequest := resource.MustParse("1")
	overrides := ApplyResourceOverrides(v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU: cpuRequest,
		},
	}, platformRequirements, assignIfUnset, true)
	assert.EqualValues(t, cpuRequest, overrides.Requests[v1.ResourceCPU])
	assert.EqualValues(t, cpuRequest, overrides.Limits[v1.ResourceCPU])

	cpuLimit := resource.MustParse("2")
	overrides = ApplyResourceOverrides(v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU: cpuRequest,
		},
		Limits: v1.ResourceList{
			v1.ResourceCPU: cpuLimit,
		},
	}, platformRequirements, assignIfUnset, true)
	assert.EqualValues(t, cpuRequest, overrides.Requests[v1.ResourceCPU])
	assert.EqualValues(t, cpuLimit, overrides.Limits[v1.ResourceCPU])

	// Request equals Limit if not set
	overrides = ApplyResourceOverrides(v1.ResourceRequirements{
		Limits: v1.ResourceList{
			v1.ResourceCPU: cpuLimit,
		},
	}, platformRequirements, assignIfUnset, true)
	assert.EqualValues(t, cpuLimit, overrides.Requests[v1.ResourceCPU])
	assert.EqualValues(t, cpuLimit, overrides.Limits[v1.ResourceCPU])
}

func TestApplyResourceOverrides_OverrideMemory(t *testing.T) {
	memoryRequest := resource.MustParse("1")
	platformRequirements := v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceMemory: resource.MustParse("3"),
		},
		Limits: v1.ResourceList{
			v1.ResourceMemory: resource.MustParse("10"),
		},
	}
	overrides := ApplyResourceOverrides(v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceMemory: memoryRequest,
		},
	}, platformRequirements, assignIfUnset, true)
	assert.EqualValues(t, memoryRequest, overrides.Requests[v1.ResourceMemory])
	assert.EqualValues(t, memoryRequest, overrides.Limits[v1.ResourceMemory])

	memoryLimit := resource.MustParse("2")
	overrides = ApplyResourceOverrides(v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceMemory: memoryRequest,
		},
		Limits: v1.ResourceList{
			v1.ResourceMemory: memoryLimit,
		},
	}, platformRequirements, assignIfUnset, true)
	assert.EqualValues(t, memoryRequest, overrides.Requests[v1.ResourceMemory])
	assert.EqualValues(t, memoryLimit, overrides.Limits[v1.ResourceMemory])

	// Request equals Limit if not set
	overrides = ApplyResourceOverrides(v1.ResourceRequirements{
		Limits: v1.ResourceList{
			v1.ResourceMemory: memoryLimit,
		},
	}, platformRequirements, assignIfUnset, true)
	assert.EqualValues(t, memoryLimit, overrides.Requests[v1.ResourceMemory])
	assert.EqualValues(t, memoryLimit, overrides.Limits[v1.ResourceMemory])
}

func TestApplyResourceOverrides_OverrideEphemeralStorage(t *testing.T) {
	ephemeralStorageRequest := resource.MustParse("1")
	overrides := ApplyResourceOverrides(v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceEphemeralStorage: ephemeralStorageRequest,
		},
	}, v1.ResourceRequirements{}, assignIfUnset, true)
	assert.EqualValues(t, ephemeralStorageRequest, overrides.Requests[v1.ResourceEphemeralStorage])
	assert.EqualValues(t, ephemeralStorageRequest, overrides.Limits[v1.ResourceEphemeralStorage])

	ephemeralStorageLimit := resource.MustParse("2")
	overrides = ApplyResourceOverrides(v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceEphemeralStorage: ephemeralStorageRequest,
		},
		Limits: v1.ResourceList{
			v1.ResourceEphemeralStorage: ephemeralStorageLimit,
		},
	}, v1.ResourceRequirements{}, assignIfUnset, true)
	assert.EqualValues(t, ephemeralStorageRequest, overrides.Requests[v1.ResourceEphemeralStorage])
	assert.EqualValues(t, ephemeralStorageLimit, overrides.Limits[v1.ResourceEphemeralStorage])

	// Request equals Limit if not set
	overrides = ApplyResourceOverrides(v1.ResourceRequirements{
		Limits: v1.ResourceList{
			v1.ResourceEphemeralStorage: ephemeralStorageLimit,
		},
	}, v1.ResourceRequirements{}, assignIfUnset, true)
	assert.EqualValues(t, ephemeralStorageLimit, overrides.Requests[v1.ResourceEphemeralStorage])
}

func TestApplyResourceOverrides_PlatformEphemeralStorageDefault(t *testing.T) {
	platformRequest := resource.MustParse("1Gi")
	platformResources := v1.ResourceRequirements{
		Requests: v1.ResourceList{v1.ResourceEphemeralStorage: platformRequest},
	}

	// assignIfUnset (true): the container of a container task and the primary container of a pod task take the default.
	got := ApplyResourceOverrides(v1.ResourceRequirements{}, platformResources, assignIfUnset, true)
	assert.EqualValues(t, got.Requests[v1.ResourceEphemeralStorage], platformRequest)
	assert.EqualValues(t, got.Limits[v1.ResourceEphemeralStorage], platformRequest)

	// !assignIfUnset (false): sidecars and init containers of a pod task are only kept in range and do not take the default.
	got = ApplyResourceOverrides(v1.ResourceRequirements{}, platformResources, !assignIfUnset, true)
	assert.NotContains(t, got.Requests, v1.ResourceEphemeralStorage)
	assert.NotContains(t, got.Limits, v1.ResourceEphemeralStorage)
}

func TestApplyResourceOverrides_RemoveStorage(t *testing.T) {
	requestedResourceQuantity := resource.MustParse("1")
	overrides := ApplyResourceOverrides(v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceMemory:           requestedResourceQuantity,
			v1.ResourceCPU:              requestedResourceQuantity,
			v1.ResourceEphemeralStorage: requestedResourceQuantity,
		},
		Limits: v1.ResourceList{
			v1.ResourceMemory:           requestedResourceQuantity,
			v1.ResourceEphemeralStorage: requestedResourceQuantity,
		},
	}, v1.ResourceRequirements{}, assignIfUnset, true)
	assert.EqualValues(t, v1.ResourceList{
		v1.ResourceMemory:           requestedResourceQuantity,
		v1.ResourceCPU:              requestedResourceQuantity,
		v1.ResourceEphemeralStorage: requestedResourceQuantity,
	}, overrides.Requests)

	assert.EqualValues(t, v1.ResourceList{
		v1.ResourceMemory:           requestedResourceQuantity,
		v1.ResourceCPU:              requestedResourceQuantity,
		v1.ResourceEphemeralStorage: requestedResourceQuantity,
	}, overrides.Limits)
}

func TestApplyResourceOverrides_OverrideGpu(t *testing.T) {
	gpuRequest := resource.MustParse("1")
	overrides := ApplyResourceOverrides(v1.ResourceRequirements{
		Requests: v1.ResourceList{
			ResourceNvidiaGPU: gpuRequest,
		},
	}, v1.ResourceRequirements{}, assignIfUnset, true)
	assert.EqualValues(t, gpuRequest, overrides.Requests[ResourceNvidiaGPU])

	overrides = ApplyResourceOverrides(v1.ResourceRequirements{
		Limits: v1.ResourceList{
			ResourceNvidiaGPU: gpuRequest,
		},
	}, v1.ResourceRequirements{}, assignIfUnset, true)
	assert.EqualValues(t, gpuRequest, overrides.Limits[ResourceNvidiaGPU])
}

// TestApplyResourceOverrides_MirrorLimitsRequest covers how an unset CPU limit is filled for each combination of task
// request, task limit, platform request (min) and platform limit (max). The plugin default CPU request is 1.
func TestApplyResourceOverrides_MirrorLimitsRequest(t *testing.T) {
	cpu := func(q string) v1.ResourceList {
		if q == "" {
			return nil
		}
		return v1.ResourceList{v1.ResourceCPU: resource.MustParse(q)}
	}

	tests := []struct {
		name              string
		request           string
		limit             string
		platformRequest   string
		platformLimit     string
		wantRequest       string
		wantLimit         string
		wantMirroredLimit string
	}{
		{
			name:        "nothing set",
			wantRequest: "1", wantLimit: "1", wantMirroredLimit: "1",
		},
		{
			name: "platform request only", platformRequest: "500m",
			wantRequest: "500m", wantLimit: "500m", wantMirroredLimit: "500m",
		},
		{
			name: "request only", request: "2", platformRequest: "500m",
			wantRequest: "2", wantLimit: "2", wantMirroredLimit: "2",
		},
		{
			name: "limit only", limit: "4", platformRequest: "500m",
			wantRequest: "4", wantLimit: "4", wantMirroredLimit: "4",
		},
		{
			name: "request and limit", request: "2", limit: "4", platformRequest: "500m",
			wantRequest: "2", wantLimit: "4", wantMirroredLimit: "4",
		},
		{
			name: "request with platform limit", request: "2", platformRequest: "500m", platformLimit: "4",
			wantRequest: "2", wantLimit: "4", wantMirroredLimit: "2",
		},
		{
			name: "platform limit only", platformLimit: "4",
			wantRequest: "1", wantLimit: "4", wantMirroredLimit: "1",
		},
		{
			name: "platform request and limit", platformRequest: "500m", platformLimit: "4",
			wantRequest: "500m", wantLimit: "4", wantMirroredLimit: "500m",
		},
		{
			name: "limit within platform limit", request: "2", limit: "3", platformRequest: "500m", platformLimit: "4",
			wantRequest: "2", wantLimit: "3", wantMirroredLimit: "3",
		},
		{
			name: "limit above platform limit", request: "2", limit: "8", platformRequest: "500m", platformLimit: "4",
			wantRequest: "2", wantLimit: "4", wantMirroredLimit: "4",
		},
		{
			name: "request above platform limit", request: "8", platformRequest: "500m", platformLimit: "4",
			wantRequest: "4", wantLimit: "4", wantMirroredLimit: "4",
		},
		{
			name: "request and limit above platform limit", request: "4", limit: "8", platformRequest: "500m",
			platformLimit: "2", wantRequest: "2", wantLimit: "2", wantMirroredLimit: "2",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, mirror := range []bool{false, true} {
				got := ApplyResourceOverrides(
					v1.ResourceRequirements{Requests: cpu(tc.request), Limits: cpu(tc.limit)},
					v1.ResourceRequirements{Requests: cpu(tc.platformRequest), Limits: cpu(tc.platformLimit)},
					assignIfUnset, mirror)

				wantLimit := tc.wantLimit
				if mirror {
					wantLimit = tc.wantMirroredLimit
				}
				assert.True(t, got.Requests.Cpu().Equal(resource.MustParse(tc.wantRequest)),
					"mirror %v: request %v", mirror, got.Requests.Cpu())
				assert.True(t, got.Limits.Cpu().Equal(resource.MustParse(wantLimit)),
					"mirror %v: limit %v", mirror, got.Limits.Cpu())
			}
		})
	}
}

// TestApplyResourceOverrides_MirrorLimitsRequestEphemeralStorage checks that an unset ephemeral storage limit
// follows mirrorLimitsRequest like CPU and memory.
func TestApplyResourceOverrides_MirrorLimitsRequestEphemeralStorage(t *testing.T) {
	request := resource.MustParse("1Gi")
	platformLimit := resource.MustParse("4Gi")
	platformResources := v1.ResourceRequirements{
		Limits: v1.ResourceList{v1.ResourceEphemeralStorage: platformLimit},
	}

	for _, tc := range []struct {
		mirror    bool
		wantLimit resource.Quantity
	}{
		{mirror: false, wantLimit: platformLimit},
		{mirror: true, wantLimit: request},
	} {
		got := ApplyResourceOverrides(v1.ResourceRequirements{
			Requests: v1.ResourceList{v1.ResourceEphemeralStorage: request},
		}, platformResources, assignIfUnset, tc.mirror)
		assert.True(t, got.Requests.StorageEphemeral().Equal(request),
			"mirror %v: request %v", tc.mirror, got.Requests.StorageEphemeral())
		assert.True(t, got.Limits.StorageEphemeral().Equal(tc.wantLimit),
			"mirror %v: limit %v", tc.mirror, got.Limits.StorageEphemeral())
	}
}

// TestApplyResourceOverrides_MirrorLimitsRequestGpu checks that an unset GPU limit always takes the request, because
// Kubernetes requires accelerator requests and limits to be equal.
func TestApplyResourceOverrides_MirrorLimitsRequestGpu(t *testing.T) {
	request := resource.MustParse("1")
	platformResources := v1.ResourceRequirements{
		Limits: v1.ResourceList{ResourceNvidiaGPU: resource.MustParse("4")},
	}

	for _, mirror := range []bool{false, true} {
		got := ApplyResourceOverrides(v1.ResourceRequirements{
			Requests: v1.ResourceList{ResourceNvidiaGPU: request},
		}, platformResources, assignIfUnset, mirror)
		gotRequest := got.Requests[ResourceNvidiaGPU]
		gotLimit := got.Limits[ResourceNvidiaGPU]
		assert.True(t, gotRequest.Equal(request), "mirror %v: request %v", mirror, gotRequest.String())
		assert.True(t, gotLimit.Equal(request), "mirror %v: limit %v", mirror, gotLimit.String())
	}
}

func TestSanitizeGPUResourceRequirements(t *testing.T) {
	t.Run("nil accelerator defaults to NVIDIA GPU", func(t *testing.T) {
		gpuRequest := resource.MustParse("4")
		requirements := v1.ResourceRequirements{
			Requests: v1.ResourceList{
				resourceGPU: gpuRequest,
			},
		}

		expectedRequirements := v1.ResourceRequirements{
			Requests: v1.ResourceList{
				ResourceNvidiaGPU: gpuRequest,
			},
		}

		SanitizeGPUResourceRequirements(&requirements, nil)
		assert.EqualValues(t, expectedRequirements, requirements)
	})

	t.Run("NVIDIA_GPU device class", func(t *testing.T) {
		gpuRequest := resource.MustParse("2")
		requirements := v1.ResourceRequirements{
			Requests: v1.ResourceList{
				resourceGPU: gpuRequest,
			},
			Limits: v1.ResourceList{
				resourceGPU: gpuRequest,
			},
		}

		accelerator := &core.GPUAccelerator{
			Device:      "nvidia-tesla-a100",
			DeviceClass: core.GPUAccelerator_NVIDIA_GPU,
		}

		expectedRequirements := v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceName("nvidia.com/gpu"): gpuRequest,
			},
			Limits: v1.ResourceList{
				v1.ResourceName("nvidia.com/gpu"): gpuRequest,
			},
		}

		SanitizeGPUResourceRequirements(&requirements, accelerator)
		assert.EqualValues(t, expectedRequirements, requirements)
	})

	t.Run("GOOGLE_TPU device class", func(t *testing.T) {
		tpuRequest := resource.MustParse("4")
		requirements := v1.ResourceRequirements{
			Requests: v1.ResourceList{
				resourceGPU: tpuRequest,
			},
			Limits: v1.ResourceList{
				resourceGPU: tpuRequest,
			},
		}

		accelerator := &core.GPUAccelerator{
			Device:      "tpu-v4",
			DeviceClass: core.GPUAccelerator_GOOGLE_TPU,
		}

		expectedRequirements := v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceName("google.com/tpu"): tpuRequest,
			},
			Limits: v1.ResourceList{
				v1.ResourceName("google.com/tpu"): tpuRequest,
			},
		}

		SanitizeGPUResourceRequirements(&requirements, accelerator)
		assert.EqualValues(t, expectedRequirements, requirements)
	})

	t.Run("AMAZON_NEURON device class", func(t *testing.T) {
		neuronRequest := resource.MustParse("1")
		requirements := v1.ResourceRequirements{
			Requests: v1.ResourceList{
				resourceGPU: neuronRequest,
			},
		}

		accelerator := &core.GPUAccelerator{
			Device:      "inferentia2",
			DeviceClass: core.GPUAccelerator_AMAZON_NEURON,
		}

		expectedRequirements := v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceName("aws.amazon.com/neuron"): neuronRequest,
			},
		}

		SanitizeGPUResourceRequirements(&requirements, accelerator)
		assert.EqualValues(t, expectedRequirements, requirements)
	})

	t.Run("AMD_GPU device class", func(t *testing.T) {
		gpuRequest := resource.MustParse("1")
		requirements := v1.ResourceRequirements{
			Requests: v1.ResourceList{
				resourceGPU: gpuRequest,
			},
		}

		accelerator := &core.GPUAccelerator{
			Device:      "amd-mi250",
			DeviceClass: core.GPUAccelerator_AMD_GPU,
		}

		expectedRequirements := v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceName("amd.com/gpu"): gpuRequest,
			},
		}

		SanitizeGPUResourceRequirements(&requirements, accelerator)
		assert.EqualValues(t, expectedRequirements, requirements)
	})

	t.Run("HABANA_GAUDI device class", func(t *testing.T) {
		gpuRequest := resource.MustParse("1")
		requirements := v1.ResourceRequirements{
			Requests: v1.ResourceList{
				resourceGPU: gpuRequest,
			},
		}

		accelerator := &core.GPUAccelerator{
			Device:      "habana-gaudi-dl1",
			DeviceClass: core.GPUAccelerator_HABANA_GAUDI,
		}

		expectedRequirements := v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceName("habana.ai/gaudi"): gpuRequest,
			},
		}

		SanitizeGPUResourceRequirements(&requirements, accelerator)
		assert.EqualValues(t, expectedRequirements, requirements)
	})
}

func TestMergeResources_EmptyIn(t *testing.T) {
	requestedResourceQuantity := resource.MustParse("1")
	expectedResources := v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceMemory:           requestedResourceQuantity,
			v1.ResourceCPU:              requestedResourceQuantity,
			v1.ResourceEphemeralStorage: requestedResourceQuantity,
		},
		Limits: v1.ResourceList{
			v1.ResourceMemory:           requestedResourceQuantity,
			v1.ResourceEphemeralStorage: requestedResourceQuantity,
		},
	}
	outResources := expectedResources.DeepCopy()
	MergeResources(v1.ResourceRequirements{}, outResources)
	assert.EqualValues(t, *outResources, expectedResources)
}

func TestMergeResources_EmptyOut(t *testing.T) {
	requestedResourceQuantity := resource.MustParse("1")
	expectedResources := v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceMemory:           requestedResourceQuantity,
			v1.ResourceCPU:              requestedResourceQuantity,
			v1.ResourceEphemeralStorage: requestedResourceQuantity,
		},
		Limits: v1.ResourceList{
			v1.ResourceMemory:           requestedResourceQuantity,
			v1.ResourceEphemeralStorage: requestedResourceQuantity,
		},
	}
	outResources := v1.ResourceRequirements{}
	MergeResources(expectedResources, &outResources)
	assert.EqualValues(t, outResources, expectedResources)
}

func TestMergeResources_PartialRequirements(t *testing.T) {
	requestedResourceQuantity := resource.MustParse("1")
	resourceList := v1.ResourceList{
		v1.ResourceMemory:           requestedResourceQuantity,
		v1.ResourceCPU:              requestedResourceQuantity,
		v1.ResourceEphemeralStorage: requestedResourceQuantity,
	}
	inResources := v1.ResourceRequirements{Requests: resourceList}
	outResources := v1.ResourceRequirements{Limits: resourceList}
	MergeResources(inResources, &outResources)
	assert.EqualValues(t, outResources, v1.ResourceRequirements{
		Requests: resourceList,
		Limits:   resourceList,
	})
}

func TestMergeResources_PartialResourceKeys(t *testing.T) {
	requestedResourceQuantity := resource.MustParse("1")
	resourceList1 := v1.ResourceList{
		v1.ResourceMemory:           requestedResourceQuantity,
		v1.ResourceEphemeralStorage: requestedResourceQuantity,
	}
	resourceList2 := v1.ResourceList{v1.ResourceCPU: requestedResourceQuantity}
	expectedResourceList := v1.ResourceList{
		v1.ResourceCPU:              requestedResourceQuantity,
		v1.ResourceMemory:           requestedResourceQuantity,
		v1.ResourceEphemeralStorage: requestedResourceQuantity,
	}
	inResources := v1.ResourceRequirements{
		Requests: resourceList1,
		Limits:   resourceList2,
	}
	outResources := v1.ResourceRequirements{
		Requests: resourceList2,
		Limits:   resourceList1,
	}
	MergeResources(inResources, &outResources)
	assert.EqualValues(t, outResources, v1.ResourceRequirements{
		Requests: expectedResourceList,
		Limits:   expectedResourceList,
	})
}

func TestToK8sContainer(t *testing.T) {
	taskTemplate := &core.TaskTemplate{
		Type: "test",
		Target: &core.TaskTemplate_Container{
			Container: &core.Container{
				Image: "myimage",
				Args: []string{
					"arg1",
					"arg2",
					"arg3",
				},
				Command: []string{
					"com1",
					"com2",
					"com3",
				},
				Env: []*core.KeyValuePair{
					{
						Key:   "k",
						Value: "v",
					},
				},
			},
		},
	}

	taskReader := &mocks.TaskReader{}
	taskReader.EXPECT().Read(mock.Anything).Return(taskTemplate, nil)

	inputReader := &mocks2.InputReader{}
	inputReader.EXPECT().GetInputPath().Return(storage.DataReference("test-data-reference"))
	inputReader.EXPECT().GetInputPrefixPath().Return(storage.DataReference("test-data-reference-prefix"))
	inputReader.EXPECT().Get(mock.Anything).Return(&core.LiteralMap{}, nil)

	outputWriter := &mocks2.OutputWriter{}
	outputWriter.EXPECT().GetOutputPrefixPath().Return("")
	outputWriter.EXPECT().GetRawOutputPrefix().Return("")
	outputWriter.EXPECT().GetCheckpointPrefix().Return("/checkpoint")
	outputWriter.EXPECT().GetPreviousCheckpointsPrefix().Return("/prev")

	mockTaskExecMetadata := mocks.TaskExecutionMetadata{}
	mockTaskOverrides := mocks.TaskOverrides{}
	mockTaskOverrides.EXPECT().GetResources().Return(&v1.ResourceRequirements{
		Limits: v1.ResourceList{
			v1.ResourceEphemeralStorage: resource.MustParse("1024Mi"),
		},
	})
	mockTaskOverrides.EXPECT().GetExtendedResources().Return(nil)
	mockTaskExecMetadata.EXPECT().GetOverrides().Return(&mockTaskOverrides)
	mockTaskExecutionID := mocks.TaskExecutionID{}
	mockTaskExecutionID.EXPECT().GetID().Return(&core.TaskExecutionIdentifier{})
	mockTaskExecutionID.EXPECT().GetGeneratedName().Return("gen_name")
	mockTaskExecMetadata.EXPECT().GetTaskExecutionID().Return(&mockTaskExecutionID)
	mockTaskExecMetadata.EXPECT().GetPlatformResources().Return(&v1.ResourceRequirements{})
	mockTaskExecMetadata.EXPECT().GetMirrorLimitsRequest().Return(false)
	mockTaskExecMetadata.EXPECT().GetEnvironmentVariables().Return(map[string]string{
		"foo": "bar",
	})
	mockTaskExecMetadata.EXPECT().GetNamespace().Return("my-namespace")
	mockTaskExecMetadata.EXPECT().GetConsoleURL().Return("")

	tCtx := &mocks.TaskExecutionContext{}
	tCtx.EXPECT().TaskExecutionMetadata().Return(&mockTaskExecMetadata)
	tCtx.EXPECT().InputReader().Return(inputReader)
	tCtx.EXPECT().TaskReader().Return(taskReader)
	tCtx.EXPECT().OutputWriter().Return(outputWriter)

	cfg := config.GetK8sPluginConfig()
	allow := false
	cfg.DefaultSecurityContext = &v1.SecurityContext{
		AllowPrivilegeEscalation: &allow,
	}
	assert.NoError(t, config.SetK8sPluginConfig(cfg))

	container, err := ToK8sContainer(context.TODO(), tCtx)
	assert.NoError(t, err)
	assert.Equal(t, container.Image, "myimage")
	assert.EqualValues(t, []string{
		"arg1",
		"arg2",
		"arg3",
	}, container.Args)
	assert.EqualValues(t, []string{
		"com1",
		"com2",
		"com3",
	}, container.Command)
	assert.EqualValues(t, []v1.EnvVar{
		{
			Name:  "k",
			Value: "v",
		},
		{
			Name:  "foo",
			Value: "bar",
		},
	}, container.Env)
	errs := validation.IsDNS1123Label(container.Name)
	assert.Nil(t, errs)
	assert.NotNil(t, container.SecurityContext)
	assert.False(t, *container.SecurityContext.AllowPrivilegeEscalation)
}

func getTemplateParametersForTest(resourceRequirements, platformResources *v1.ResourceRequirements, includeConsoleURL bool, consoleURL string) template.Parameters {
	return getTemplateParametersForTestWithMirror(resourceRequirements, platformResources, includeConsoleURL,
		consoleURL, false)
}

// getTemplateParametersForTestWithMirror is getTemplateParametersForTest with a chosen GetMirrorLimitsRequest value.
func getTemplateParametersForTestWithMirror(resourceRequirements, platformResources *v1.ResourceRequirements,
	includeConsoleURL bool, consoleURL string, mirrorLimitsRequest bool) template.Parameters {
	mockTaskExecMetadata := mocks.TaskExecutionMetadata{}
	mockTaskExecutionID := mocks.TaskExecutionID{}
	mockTaskExecutionID.EXPECT().GetUniqueNodeID().Return("unique_node_id")
	mockTaskExecutionID.EXPECT().GetGeneratedName().Return("gen_name")
	mockTaskExecutionID.EXPECT().GetID().Return(&core.TaskExecutionIdentifier{
		TaskId: &core.Identifier{
			ResourceType: core.ResourceType_TASK,
			Project:      "p1",
			Domain:       "d1",
			Name:         "task_name",
			Version:      "v1",
		},
		NodeExecutionId: &core.NodeExecutionIdentifier{
			NodeId: "node_id",
			ExecutionId: &core.WorkflowExecutionIdentifier{
				Project: "p2",
				Domain:  "d2",
				Name:    "n2",
			},
		},
		RetryAttempt: 1,
	})
	mockTaskExecMetadata.EXPECT().GetTaskExecutionID().Return(&mockTaskExecutionID)

	mockOverrides := mocks.TaskOverrides{}
	mockOverrides.EXPECT().GetResources().Return(resourceRequirements)
	mockTaskExecMetadata.EXPECT().GetOverrides().Return(&mockOverrides)
	mockTaskExecMetadata.EXPECT().GetPlatformResources().Return(platformResources)
	mockTaskExecMetadata.EXPECT().GetMirrorLimitsRequest().Return(mirrorLimitsRequest)
	mockTaskExecMetadata.EXPECT().GetEnvironmentVariables().Return(nil)
	mockTaskExecMetadata.EXPECT().GetNamespace().Return("my-namespace")
	mockTaskExecMetadata.EXPECT().GetConsoleURL().Return(consoleURL)

	mockInputReader := mocks2.InputReader{}
	mockInputPath := storage.DataReference("s3://input/path")
	mockInputReader.EXPECT().GetInputPath().Return(mockInputPath)
	mockInputReader.EXPECT().GetInputPrefixPath().Return(mockInputPath)
	mockInputReader.EXPECT().Get(mock.Anything).Return(nil, nil)

	mockOutputPath := mocks2.OutputFilePaths{}
	mockOutputPathPrefix := storage.DataReference("s3://output/path")
	mockOutputPath.EXPECT().GetRawOutputPrefix().Return(mockOutputPathPrefix)
	mockOutputPath.EXPECT().GetOutputPrefixPath().Return(mockOutputPathPrefix)
	mockOutputPath.EXPECT().GetCheckpointPrefix().Return("/checkpoint")
	mockOutputPath.EXPECT().GetPreviousCheckpointsPrefix().Return("/prev")

	return template.Parameters{
		TaskExecMetadata:  &mockTaskExecMetadata,
		Inputs:            &mockInputReader,
		OutputPath:        &mockOutputPath,
		IncludeConsoleURL: includeConsoleURL,
	}
}

func TestAddFlyteCustomizationsToContainer(t *testing.T) {
	templateParameters := getTemplateParametersForTest(&v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceEphemeralStorage: resource.MustParse("1024Mi"),
		},
		Limits: v1.ResourceList{
			v1.ResourceEphemeralStorage: resource.MustParse("2048Mi"),
		},
	}, nil, false, "")
	container := &v1.Container{
		Command: []string{
			"{{ .Input }}",
		},
		Args: []string{
			"{{ .OutputPrefix }}",
		},
	}
	err := AddFlyteCustomizationsToContainer(context.TODO(), templateParameters, ResourceCustomizationModeAssignResources, container, nil)
	assert.NoError(t, err)
	assert.EqualValues(t, container.Args, []string{"s3://output/path"})
	assert.EqualValues(t, container.Command, []string{"s3://input/path"})
	assert.Len(t, container.Resources.Limits, 3)
	assert.Len(t, container.Resources.Requests, 3)
	assert.Len(t, container.Env, 13)
}

func TestAddFlyteCustomizationsToContainer_Resources(t *testing.T) {
	container := &v1.Container{
		Command: []string{
			"{{ .Input }}",
		},
		Args: []string{
			"{{ .OutputPrefix }}",
		},
		Resources: v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceCPU: resource.MustParse("1"),
			},
			Limits: v1.ResourceList{
				v1.ResourceCPU: resource.MustParse("10"),
			},
		},
	}

	t.Run("merge requests/limits for pod tasks - primary container", func(t *testing.T) {
		templateParameters := getTemplateParametersForTest(&v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceMemory: resource.MustParse("2"),
			},
		}, &v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceMemory: resource.MustParse("2"),
			},
			Limits: v1.ResourceList{
				v1.ResourceMemory: resource.MustParse("20"),
			},
		}, false, "")
		err := AddFlyteCustomizationsToContainer(context.TODO(), templateParameters, ResourceCustomizationModeMergeExistingResources, container, nil)
		assert.NoError(t, err)
		assert.True(t, container.Resources.Requests.Cpu().Equal(resource.MustParse("1")))
		assert.True(t, container.Resources.Limits.Cpu().Equal(resource.MustParse("10")))
		assert.True(t, container.Resources.Requests.Memory().Equal(resource.MustParse("2")))
		assert.True(t, container.Resources.Limits.Memory().Equal(resource.MustParse("20")))
	})
	t.Run("mirror limits request - unset limit takes the request", func(t *testing.T) {
		// Same inputs as the primary container case, but with mirrorLimitsRequest the unset memory limit takes the
		// request instead of the platform limit.
		container := &v1.Container{
			Command: []string{
				"{{ .Input }}",
			},
			Args: []string{
				"{{ .OutputPrefix }}",
			},
		}
		templateParameters := getTemplateParametersForTestWithMirror(&v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceMemory: resource.MustParse("2"),
			},
		}, &v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceMemory: resource.MustParse("2"),
			},
			Limits: v1.ResourceList{
				v1.ResourceMemory: resource.MustParse("20"),
			},
		}, false, "", true)
		err := AddFlyteCustomizationsToContainer(context.TODO(), templateParameters,
			ResourceCustomizationModeMergeExistingResources, container, nil)
		assert.NoError(t, err)
		assert.True(t, container.Resources.Requests.Memory().Equal(resource.MustParse("2")))
		assert.True(t, container.Resources.Limits.Memory().Equal(resource.MustParse("2")))
	})
	t.Run("enforce merge requests/limits for pod tasks - values from task overrides", func(t *testing.T) {
		templateParameters := getTemplateParametersForTest(&v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceMemory: resource.MustParse("2"),
			},
			Limits: v1.ResourceList{
				v1.ResourceMemory: resource.MustParse("200"),
			},
		}, &v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceMemory: resource.MustParse("2"),
			},
			Limits: v1.ResourceList{
				v1.ResourceMemory: resource.MustParse("20"),
			},
		}, false, "")
		err := AddFlyteCustomizationsToContainer(context.TODO(), templateParameters, ResourceCustomizationModeMergeExistingResources, container, nil)
		assert.NoError(t, err)
		assert.True(t, container.Resources.Requests.Cpu().Equal(resource.MustParse("1")))
		assert.True(t, container.Resources.Limits.Cpu().Equal(resource.MustParse("10")))
		assert.True(t, container.Resources.Requests.Memory().Equal(resource.MustParse("2")))
		assert.True(t, container.Resources.Limits.Memory().Equal(resource.MustParse("20")))
	})
	t.Run("enforce requests/limits for pod tasks - values from container", func(t *testing.T) {
		container := &v1.Container{
			Command: []string{
				"{{ .Input }}",
			},
			Args: []string{
				"{{ .OutputPrefix }}",
			},
			Resources: v1.ResourceRequirements{
				Requests: v1.ResourceList{
					v1.ResourceCPU: resource.MustParse("100"),
				},
				Limits: v1.ResourceList{
					v1.ResourceCPU: resource.MustParse("100"),
				},
			},
		}

		templateParameters := getTemplateParametersForTest(&v1.ResourceRequirements{}, &v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("1"),
				v1.ResourceMemory: resource.MustParse("2"),
			},
			Limits: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("10"),
				v1.ResourceMemory: resource.MustParse("20"),
			},
		}, false, "")
		err := AddFlyteCustomizationsToContainer(context.TODO(), templateParameters, ResourceCustomizationModeMergeExistingResources, container, nil)
		assert.NoError(t, err)
		assert.True(t, container.Resources.Requests.Cpu().Equal(resource.MustParse("10")))
		assert.True(t, container.Resources.Limits.Cpu().Equal(resource.MustParse("10")))
		assert.True(t, container.Resources.Requests.Memory().Equal(resource.MustParse("2")))
		assert.True(t, container.Resources.Limits.Memory().Equal(resource.MustParse("20")))
	})
	t.Run("ensure gpu resource overriding works for tasks with pod templates", func(t *testing.T) {
		container := &v1.Container{
			Command: []string{
				"{{ .Input }}",
			},
			Args: []string{
				"{{ .OutputPrefix }}",
			},
			Resources: v1.ResourceRequirements{
				Requests: v1.ResourceList{
					resourceGPU: resource.MustParse("2"), // Tasks with pod templates request resource via the "gpu" key
				},
				Limits: v1.ResourceList{
					resourceGPU: resource.MustParse("2"),
				},
			},
		}

		overrideRequests := v1.ResourceList{
			ResourceNvidiaGPU: resource.MustParse("4"), // Resource overrides specify the "nvidia.com/gpu" key
		}

		overrideLimits := v1.ResourceList{
			ResourceNvidiaGPU: resource.MustParse("4"),
		}

		templateParameters := getTemplateParametersForTest(&v1.ResourceRequirements{
			Requests: overrideRequests,
			Limits:   overrideLimits,
		}, &v1.ResourceRequirements{}, false, "")

		err := AddFlyteCustomizationsToContainer(context.TODO(), templateParameters, ResourceCustomizationModeMergeExistingResources, container, nil)
		assert.NoError(t, err)
		assert.Equal(t, container.Resources.Requests[ResourceNvidiaGPU], overrideRequests[ResourceNvidiaGPU])
		assert.Equal(t, container.Resources.Limits[ResourceNvidiaGPU], overrideLimits[ResourceNvidiaGPU])
	})
	t.Run("ensure ExtendedResources.gpu_accelerator.device_class is respected when setting gpu resources", func(t *testing.T) {
		container := &v1.Container{
			Command: []string{
				"{{ .Input }}",
			},
			Args: []string{
				"{{ .OutputPrefix }}",
			},
			Resources: v1.ResourceRequirements{
				Requests: v1.ResourceList{
					resourceGPU: resource.MustParse("2"),
				},
				Limits: v1.ResourceList{
					resourceGPU: resource.MustParse("2"),
				},
			},
		}

		tpuExtendedResources := &core.ExtendedResources{
			GpuAccelerator: &core.GPUAccelerator{
				Device:      "tpu-v4",
				DeviceClass: core.GPUAccelerator_GOOGLE_TPU,
			},
		}

		templateParameters := getTemplateParametersForTest(&v1.ResourceRequirements{}, &v1.ResourceRequirements{}, false, "")

		err := AddFlyteCustomizationsToContainer(context.TODO(), templateParameters, ResourceCustomizationModeMergeExistingResources, container, tpuExtendedResources)
		assert.NoError(t, err)

		// Verify generic "gpu" key is removed
		_, hasGenericGPU := container.Resources.Requests[resourceGPU]
		assert.False(t, hasGenericGPU)

		// Verify TPU resource is set correctly
		expectedTPU := resource.MustParse("2")
		assert.Equal(t, expectedTPU, container.Resources.Requests[v1.ResourceName("google.com/tpu")])
		assert.Equal(t, expectedTPU, container.Resources.Limits[v1.ResourceName("google.com/tpu")])
	})
}

func TestAddFlyteCustomizationsToContainer_ValidateExistingResources(t *testing.T) {
	container := &v1.Container{
		Command: []string{
			"{{ .Input }}",
		},
		Args: []string{
			"{{ .OutputPrefix }}",
		},
		Resources: v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceCPU: resource.MustParse("100"),
			},
			Limits: v1.ResourceList{
				v1.ResourceCPU: resource.MustParse("200"),
			},
		},
	}
	templateParameters := getTemplateParametersForTest(&v1.ResourceRequirements{}, &v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("1"),
			v1.ResourceMemory: resource.MustParse("2"),
		},
		Limits: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("10"),
			v1.ResourceMemory: resource.MustParse("20"),
		},
	}, false, "")
	err := AddFlyteCustomizationsToContainer(context.TODO(), templateParameters, ResourceCustomizationModeEnsureExistingResourcesInRange, container, nil)
	assert.NoError(t, err)

	assert.True(t, container.Resources.Requests.Cpu().Equal(resource.MustParse("10")))
	assert.True(t, container.Resources.Limits.Cpu().Equal(resource.MustParse("10")))
}

func TestAddFlyteCustomizationsToContainer_GPUResourceOverride(t *testing.T) {
	type testCase struct {
		name              string
		initialResources  v1.ResourceRequirements
		overrideResources v1.ResourceRequirements
		extendedResources *core.ExtendedResources
		customizationMode ResourceCustomizationMode
		expectedRequests  v1.ResourceList
		expectedLimits    v1.ResourceList
	}

	tests := []testCase{
		{
			name:             "override gpu: 1 translates to nvidia.com/gpu",
			initialResources: v1.ResourceRequirements{},
			overrideResources: v1.ResourceRequirements{
				Requests: v1.ResourceList{resourceGPU: resource.MustParse("1")},
				Limits:   v1.ResourceList{resourceGPU: resource.MustParse("1")},
			},
			extendedResources: nil,
			customizationMode: ResourceCustomizationModeAssignResources,
			expectedRequests: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("1"),
				v1.ResourceMemory: resource.MustParse("1Gi"),
				ResourceNvidiaGPU: resource.MustParse("1"),
			},
			expectedLimits: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("1"),
				v1.ResourceMemory: resource.MustParse("1Gi"),
				ResourceNvidiaGPU: resource.MustParse("1"),
			},
		},
		{
			name:             "override gpu: 1 with extended resources for TPU",
			initialResources: v1.ResourceRequirements{},
			overrideResources: v1.ResourceRequirements{
				Requests: v1.ResourceList{resourceGPU: resource.MustParse("1")},
			},
			extendedResources: &core.ExtendedResources{
				GpuAccelerator: &core.GPUAccelerator{
					Device:      "tpu-v4",
					DeviceClass: core.GPUAccelerator_GOOGLE_TPU,
				},
			},
			customizationMode: ResourceCustomizationModeAssignResources,
			expectedRequests: v1.ResourceList{
				v1.ResourceCPU:                    resource.MustParse("1"),
				v1.ResourceMemory:                 resource.MustParse("1Gi"),
				v1.ResourceName("google.com/tpu"): resource.MustParse("1"),
			},
			expectedLimits: v1.ResourceList{
				v1.ResourceCPU:                    resource.MustParse("1"),
				v1.ResourceMemory:                 resource.MustParse("1Gi"),
				v1.ResourceName("google.com/tpu"): resource.MustParse("1"),
			},
		},
		{
			name: "merge mode - override gpu on container with existing cpu/memory resources",
			initialResources: v1.ResourceRequirements{
				Requests: v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("2"),
					v1.ResourceMemory: resource.MustParse("4Gi"),
				},
				Limits: v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("4"),
					v1.ResourceMemory: resource.MustParse("8Gi"),
				},
			},
			overrideResources: v1.ResourceRequirements{
				Requests: v1.ResourceList{resourceGPU: resource.MustParse("2")},
				Limits:   v1.ResourceList{resourceGPU: resource.MustParse("2")},
			},
			extendedResources: nil,
			customizationMode: ResourceCustomizationModeMergeExistingResources,
			expectedRequests: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("2"),
				v1.ResourceMemory: resource.MustParse("4Gi"),
				ResourceNvidiaGPU: resource.MustParse("2"),
			},
			expectedLimits: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("4"),
				v1.ResourceMemory: resource.MustParse("8Gi"),
				ResourceNvidiaGPU: resource.MustParse("2"),
			},
		},
		{
			name: "merge mode - override gpu replaces existing gpu in container",
			initialResources: v1.ResourceRequirements{
				Requests: v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("2"),
					v1.ResourceMemory: resource.MustParse("4Gi"),
					resourceGPU:       resource.MustParse("1"),
				},
				Limits: v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("4"),
					v1.ResourceMemory: resource.MustParse("8Gi"),
					resourceGPU:       resource.MustParse("1"),
				},
			},
			overrideResources: v1.ResourceRequirements{
				Requests: v1.ResourceList{resourceGPU: resource.MustParse("4")},
				Limits:   v1.ResourceList{resourceGPU: resource.MustParse("4")},
			},
			extendedResources: nil,
			customizationMode: ResourceCustomizationModeMergeExistingResources,
			expectedRequests: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("2"),
				v1.ResourceMemory: resource.MustParse("4Gi"),
				ResourceNvidiaGPU: resource.MustParse("4"),
			},
			expectedLimits: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("4"),
				v1.ResourceMemory: resource.MustParse("8Gi"),
				ResourceNvidiaGPU: resource.MustParse("4"),
			},
		},
		{
			name: "merge mode - override gpu with TPU on container with existing resources",
			initialResources: v1.ResourceRequirements{
				Requests: v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("8"),
					v1.ResourceMemory: resource.MustParse("16Gi"),
					resourceGPU:       resource.MustParse("1"),
				},
				Limits: v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("16"),
					v1.ResourceMemory: resource.MustParse("32Gi"),
					resourceGPU:       resource.MustParse("1"),
				},
			},
			overrideResources: v1.ResourceRequirements{
				Requests: v1.ResourceList{resourceGPU: resource.MustParse("8")},
				Limits:   v1.ResourceList{resourceGPU: resource.MustParse("8")},
			},
			extendedResources: &core.ExtendedResources{
				GpuAccelerator: &core.GPUAccelerator{
					Device:      "tpu-v5e",
					DeviceClass: core.GPUAccelerator_GOOGLE_TPU,
				},
			},
			customizationMode: ResourceCustomizationModeMergeExistingResources,
			expectedRequests: v1.ResourceList{
				v1.ResourceCPU:                    resource.MustParse("8"),
				v1.ResourceMemory:                 resource.MustParse("16Gi"),
				v1.ResourceName("google.com/tpu"): resource.MustParse("8"),
			},
			expectedLimits: v1.ResourceList{
				v1.ResourceCPU:                    resource.MustParse("16"),
				v1.ResourceMemory:                 resource.MustParse("32Gi"),
				v1.ResourceName("google.com/tpu"): resource.MustParse("8"),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			container := &v1.Container{
				Command:   []string{"{{ .Input }}"},
				Args:      []string{"{{ .OutputPrefix }}"},
				Resources: tc.initialResources,
			}

			overrideResources := tc.overrideResources
			templateParameters := getTemplateParametersForTest(
				&overrideResources,
				&v1.ResourceRequirements{},
				false,
				"",
			)

			err := AddFlyteCustomizationsToContainer(
				context.TODO(),
				templateParameters,
				tc.customizationMode,
				container,
				tc.extendedResources,
			)
			assert.NoError(t, err)

			// Verify requests match exactly
			assert.Equal(t, len(tc.expectedRequests), len(container.Resources.Requests),
				"requests should have exactly %d resources", len(tc.expectedRequests))
			for resourceName, expectedQuantity := range tc.expectedRequests {
				actualQuantity := container.Resources.Requests[resourceName]
				assert.True(t, expectedQuantity.Equal(actualQuantity),
					"expected %s=%s in requests, got %s", resourceName, expectedQuantity.String(), actualQuantity.String())
			}

			// Verify limits match exactly
			assert.Equal(t, len(tc.expectedLimits), len(container.Resources.Limits),
				"limits should have exactly %d resources", len(tc.expectedLimits))
			for resourceName, expectedQuantity := range tc.expectedLimits {
				actualQuantity := container.Resources.Limits[resourceName]
				assert.True(t, expectedQuantity.Equal(actualQuantity),
					"expected %s=%s in limits, got %s", resourceName, expectedQuantity.String(), actualQuantity.String())
			}
		})
	}
}

func TestAddFlyteCustomizationsToContainer_ValidateEnvFrom(t *testing.T) {
	configMapSource := v1.EnvFromSource{
		ConfigMapRef: &v1.ConfigMapEnvSource{
			LocalObjectReference: v1.LocalObjectReference{
				Name: "my-configmap",
			},
		},
	}
	secretSource := v1.EnvFromSource{
		SecretRef: &v1.SecretEnvSource{
			LocalObjectReference: v1.LocalObjectReference{
				Name: "my-secret",
			},
		},
	}

	container := &v1.Container{
		Command: []string{
			"{{ .Input }}",
		},
		Args: []string{
			"{{ .OutputPrefix }}",
		},
		EnvFrom: []v1.EnvFromSource{
			configMapSource,
			secretSource,
		},
	}

	err := AddFlyteCustomizationsToContainer(context.TODO(), getTemplateParametersForTest(nil, nil, false, ""), ResourceCustomizationModeEnsureExistingResourcesInRange, container, nil)
	assert.NoError(t, err)

	assert.Len(t, container.EnvFrom, 2)
	assert.Equal(t, container.EnvFrom[0], configMapSource)
	assert.Equal(t, container.EnvFrom[1], secretSource)
}

func TestApplyResourceOverridesMIGPartitionResource(t *testing.T) {
	const migResource = v1.ResourceName("nvidia.com/mig-1g.5gb")
	migMixedConfig(t, "nvidia.com/mig-{partition}")

	t.Run("platform GPU limit caps the partition count", func(t *testing.T) {
		out := ApplyResourceOverrides(v1.ResourceRequirements{
			Requests: v1.ResourceList{migResource: resource.MustParse("4")},
			Limits:   v1.ResourceList{migResource: resource.MustParse("4")},
		}, v1.ResourceRequirements{
			Limits: v1.ResourceList{ResourceNvidiaGPU: resource.MustParse("2")},
		}, assignIfUnset, true)
		assert.Equal(t, resource.MustParse("2"), out.Requests[migResource])
		assert.Equal(t, resource.MustParse("2"), out.Limits[migResource])
		assert.NotContains(t, out.Limits, v1.ResourceName(ResourceNvidiaGPU))
	})

	t.Run("limit only is mirrored to the request", func(t *testing.T) {
		out := ApplyResourceOverrides(v1.ResourceRequirements{
			Limits: v1.ResourceList{migResource: resource.MustParse("1")},
		}, v1.ResourceRequirements{}, assignIfUnset, true)
		assert.Equal(t, resource.MustParse("1"), out.Requests[migResource])
	})

	t.Run("platform limit for the partition resource wins", func(t *testing.T) {
		out := ApplyResourceOverrides(v1.ResourceRequirements{
			Limits: v1.ResourceList{migResource: resource.MustParse("4")},
		}, v1.ResourceRequirements{
			Limits: v1.ResourceList{
				ResourceNvidiaGPU: resource.MustParse("2"),
				migResource:       resource.MustParse("3"),
			},
		}, assignIfUnset, true)
		assert.Equal(t, resource.MustParse("3"), out.Limits[migResource])
	})

	t.Run("partition request does not hide the platform GPU limit", func(t *testing.T) {
		out := ApplyResourceOverrides(v1.ResourceRequirements{
			Limits: v1.ResourceList{migResource: resource.MustParse("4")},
		}, v1.ResourceRequirements{
			Requests: v1.ResourceList{migResource: resource.MustParse("1")},
			Limits:   v1.ResourceList{ResourceNvidiaGPU: resource.MustParse("2")},
		}, assignIfUnset, true)
		assert.Equal(t, resource.MustParse("2"), out.Limits[migResource])
	})

	t.Run("whole GPUs keep the platform GPU limit", func(t *testing.T) {
		out := ApplyResourceOverrides(v1.ResourceRequirements{
			Limits: v1.ResourceList{ResourceNvidiaGPU: resource.MustParse("4")},
		}, v1.ResourceRequirements{
			Limits: v1.ResourceList{ResourceNvidiaGPU: resource.MustParse("2")},
		}, assignIfUnset, true)
		assert.Equal(t, resource.MustParse("2"), out.Limits[ResourceNvidiaGPU])
	})
}

func TestSanitizeGPUResourceRequirementsMIGPartitionResource(t *testing.T) {
	const migResource = v1.ResourceName("nvidia.com/mig-3g.20gb")
	migMixedConfig(t, "nvidia.com/mig-{partition}")
	partitioned := &core.GPUAccelerator{
		PartitionSizeValue: &core.GPUAccelerator_PartitionSize{PartitionSize: "3g.20gb"},
	}

	resources := v1.ResourceRequirements{
		Requests: v1.ResourceList{resourceGPU: resource.MustParse("1")},
		Limits:   v1.ResourceList{ResourceNvidiaGPU: resource.MustParse("1")},
	}
	SanitizeGPUResourceRequirements(&resources, partitioned)
	assert.Equal(t, v1.ResourceList{migResource: resource.MustParse("1")}, resources.Requests)
	assert.Equal(t, v1.ResourceList{migResource: resource.MustParse("1")}, resources.Limits)

	resources = v1.ResourceRequirements{
		Requests: v1.ResourceList{resourceGPU: resource.MustParse("1")},
		Limits:   v1.ResourceList{resourceGPU: resource.MustParse("1")},
	}
	SanitizeGPUResourceRequirements(&resources, &core.GPUAccelerator{Device: "a100"})
	assert.Equal(t, v1.ResourceList{ResourceNvidiaGPU: resource.MustParse("1")}, resources.Requests)
	assert.Equal(t, v1.ResourceList{ResourceNvidiaGPU: resource.MustParse("1")}, resources.Limits)
}
