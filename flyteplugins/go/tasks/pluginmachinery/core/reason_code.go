package core

import (
	"fmt"
	"regexp"
	"slices"
	"sync"
)

// ReasonCode says why a task is in a phase before running, as one of a fixed set of values.
// It complements the free-text reason on PhaseInfo: the text is written for people and carries
// unbounded detail such as pod and node names, the code is for programs. Consumers can branch on it
// or use its name as a metric label without parsing the text.
//
// The codes below are the ones the shared pod and Kubernetes code sets. Their numbers are part of
// the API and never change; a new code takes the next free number below ReasonCodePluginMin.
// A plugin outside this repository with its own kinds of wait registers its codes with
// MustRegisterReasonCode.
type ReasonCode int32

const (
	// ReasonCodeUnspecified means the plugin gave no code for the phase.
	ReasonCodeUnspecified ReasonCode = 0
	// ReasonCodeNamespaceQuota means the resource was not created because a ResourceQuota in its
	// namespace is full. It is created once other usage in the namespace goes down.
	ReasonCodeNamespaceQuota ReasonCode = 1
	// ReasonCodePreviousResourceTerminating means the resource was not created because the one from
	// an earlier attempt still holds its name while it terminates.
	ReasonCodePreviousResourceTerminating ReasonCode = 2
	// ReasonCodeUnschedulable means the pod exists and the scheduler found no node for it.
	ReasonCodeUnschedulable ReasonCode = 3
	// ReasonCodeSchedulingGated means the pod exists and a scheduling gate keeps the scheduler
	// from considering it yet.
	ReasonCodeSchedulingGated ReasonCode = 4
	// ReasonCodePodInitializing means the pod is on a node and its init containers are running.
	ReasonCodePodInitializing ReasonCode = 5
	// ReasonCodeContainerCreating means the pod is on a node and a container is being created,
	// which includes a first image pull that has not failed.
	ReasonCodeContainerCreating ReasonCode = 6
	// ReasonCodeImagePullError means an image pull failed and is being retried.
	ReasonCodeImagePullError ReasonCode = 7
	// ReasonCodeContainerCreateError means the container runtime failed to create a container and
	// is retrying.
	ReasonCodeContainerCreateError ReasonCode = 8
	// ReasonCodeContainerConfigError means a container cannot be created from its configuration,
	// for example because it refers to a missing secret or config map.
	ReasonCodeContainerConfigError ReasonCode = 9

	// ReasonCodePluginMin is the first number a plugin outside this repository may register.
	// Numbers below it are reserved for the codes defined here.
	ReasonCodePluginMin ReasonCode = 1000
)

const (
	reasonCodeUnspecifiedName = "unspecified"
	reasonCodeUnknownName     = "unknown"
)

// reasonCodeNamePattern keeps names usable as metric label values and bounded in length.
var reasonCodeNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

var (
	reasonCodesMu   sync.RWMutex
	reasonCodeNames = map[ReasonCode]string{
		ReasonCodeNamespaceQuota:              "namespace_quota",
		ReasonCodePreviousResourceTerminating: "previous_resource_terminating",
		ReasonCodeUnschedulable:               "unschedulable",
		ReasonCodeSchedulingGated:             "scheduling_gated",
		ReasonCodePodInitializing:             "pod_initializing",
		ReasonCodeContainerCreating:           "container_creating",
		ReasonCodeImagePullError:              "image_pull_error",
		ReasonCodeContainerCreateError:        "container_create_error",
		ReasonCodeContainerConfigError:        "container_config_error",
	}
)

// String returns the name of the code: "unspecified" for ReasonCodeUnspecified, and "unknown" for
// a number that is neither defined here nor registered. Every other number has its own name, so
// the set of strings this returns is as fixed as the set of codes.
func (c ReasonCode) String() string {
	if c == ReasonCodeUnspecified {
		return reasonCodeUnspecifiedName
	}
	reasonCodesMu.RLock()
	defer reasonCodesMu.RUnlock()
	if name, ok := reasonCodeNames[c]; ok {
		return name
	}
	return reasonCodeUnknownName
}

// Known reports whether the code is defined here or registered. ReasonCodeUnspecified is not.
func (c ReasonCode) Known() bool {
	reasonCodesMu.RLock()
	defer reasonCodesMu.RUnlock()
	_, ok := reasonCodeNames[c]
	return ok
}

// ReasonCodes returns every known code in ascending order: the ones defined here and the ones
// registered so far. ReasonCodeUnspecified is not included. A consumer that handles codes one by
// one can test against this list that it covers them all.
func ReasonCodes() []ReasonCode {
	reasonCodesMu.RLock()
	defer reasonCodesMu.RUnlock()
	codes := make([]ReasonCode, 0, len(reasonCodeNames))
	for code := range reasonCodeNames {
		codes = append(codes, code)
	}
	slices.Sort(codes)
	return codes
}

// MustRegisterReasonCode adds a code a plugin outside this repository defines, under the name
// String returns for it. Call it while the program starts, for example from a package-level
// variable. It panics when the number is below ReasonCodePluginMin, when the number or the name is
// already taken, or when the name is not lower snake case of at most 63 characters. Two plugins
// linked into one binary that pick the same number therefore fail at startup instead of reporting
// each other's code.
func MustRegisterReasonCode(code ReasonCode, name string) ReasonCode {
	if code < ReasonCodePluginMin {
		panic(fmt.Sprintf("reason code %d (%q) is below ReasonCodePluginMin (%d)", code, name, ReasonCodePluginMin))
	}
	if !reasonCodeNamePattern.MatchString(name) || name == reasonCodeUnspecifiedName || name == reasonCodeUnknownName {
		panic(fmt.Sprintf("reason code %d has an invalid name %q", code, name))
	}

	reasonCodesMu.Lock()
	defer reasonCodesMu.Unlock()
	if existing, ok := reasonCodeNames[code]; ok {
		panic(fmt.Sprintf("reason code %d is already registered as %q, cannot register it as %q", code, existing, name))
	}
	for existing, existingName := range reasonCodeNames {
		if existingName == name {
			panic(fmt.Sprintf("reason code name %q is already taken by code %d, cannot give it to %d", name, existing, code))
		}
	}
	reasonCodeNames[code] = name
	return code
}
