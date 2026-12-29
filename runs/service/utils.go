package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/api/validate/content"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	flyteIdlCore "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/project"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/project/projectconnect"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
)

// truncateToValidUTF8 cuts s to at most limit bytes, backing off to the previous
// rune boundary so a multi-byte character is never split.
func truncateToValidUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

// truncateShortDescription truncates the short description to 255 bytes (on a UTF-8 boundary) if it exceeds the maximum length.
func truncateShortDescription(description string) string {
	return truncateToValidUTF8(description, 255)
}

// truncateLongDescription truncates the long description to 2048 bytes (on a UTF-8 boundary) if it exceeds the maximum length.
func truncateLongDescription(description string) string {
	return truncateToValidUTF8(description, 2048)
}

func CoalesceNullString(s sql.NullString) string {
	if s.Valid {
		return s.String
	}
	return ""
}

// foldRunStartTimeIntoHash incorporates the run start time into an offloaded inputs hash when the
// trigger binds its scheduled time to an input variable (kickoffArg, set via flyte.TriggerTime). That
// time-bound input is not part of the offloaded blob, so without this every fire of the trigger would
// share a cache key and a cacheable task would return stale outputs from the first fire.
//
// It is a no-op when the trigger has no kickoff arg (the time is not a declared input), no run start
// time is set, OR the kickoff arg is in the task's cache_ignore_input_vars. The last case is the user
// explicitly excluding the trigger time from the cache key (flyte.Cache(ignored_inputs=...)): folding
// it back in would override that intent and force a cache miss every fire.
func foldRunStartTimeIntoHash(inputsHash, kickoffArg string, ts *timestamppb.Timestamp, cacheIgnoredVars []string) string {
	if kickoffArg == "" || ts == nil || slices.Contains(cacheIgnoredVars, kickoffArg) {
		return inputsHash
	}
	return inputsHash + "|runStartTime=" + ts.AsTime().UTC().Format(time.RFC3339Nano)
}

// generateCacheKeyForTask generates a cache key for a task using a precomputed inputs hash.
func generateCacheKeyForTask(taskTemplate *flyteIdlCore.TaskTemplate, inputsHash string) (string, error) {
	taskInterface := taskTemplate.GetInterface()
	interfaceHash, err := hashInterface(taskInterface)
	if err != nil {
		return "", errors.Wrap(err, "failed to hash interface")
	}

	taskName := taskTemplate.GetId().GetName()
	cacheVersion := taskTemplate.GetMetadata().GetDiscoveryVersion()

	data := fmt.Sprintf("%s%s%s%s", inputsHash, taskName, interfaceHash, cacheVersion)
	hash := sha256.Sum256([]byte(data))
	return base64.StdEncoding.EncodeToString(hash[:]), nil
}

// computeFilteredInputsHash filters out cache-ignored inputs and returns the hash.
func computeFilteredInputsHash(taskTemplate *flyteIdlCore.TaskTemplate, inputs *task.Inputs) (string, error) {
	ignoredInputsVars := taskTemplate.GetMetadata().GetCacheIgnoreInputVars()
	if ignoredInputsVars == nil {
		ignoredInputsVars = []string{}
	}

	var filteredInputs []*task.NamedLiteral
	for _, namedLiteral := range inputs.GetLiterals() {
		if !slices.Contains(ignoredInputsVars, namedLiteral.GetName()) {
			filteredInputs = append(filteredInputs, namedLiteral)
		}
	}

	return hashInputs(&task.Inputs{Literals: filteredInputs})
}

// hashInterface computes a SHA-256 hash of the given TypedInterface matching the hashing logic in the sdk
func hashInterface(iface *flyteIdlCore.TypedInterface) (string, error) {
	if iface == nil {
		return "", nil
	}

	marshaller := proto.MarshalOptions{Deterministic: true}
	serializedInterface, err := marshaller.Marshal(iface)
	if err != nil {
		return "", errors.Wrap(err, "failed to marshal interface")
	}

	hash := sha256.Sum256(serializedInterface)
	return base64.StdEncoding.EncodeToString(hash[:]), nil
}

// hashInputs computes a SHA-256 hash of the given Inputs matching the hashing logic in the sdk
func hashInputs(inputs *task.Inputs) (string, error) {
	if inputs == nil {
		return "", nil
	}

	marshaller := proto.MarshalOptions{Deterministic: true}
	marshaledInputs, err := marshaller.Marshal(inputs)
	if err != nil {
		return "", errors.Wrapf(err, "failed to marshal inputs")
	}

	hash := sha256.Sum256(marshaledInputs)
	return base64.StdEncoding.EncodeToString(hash[:]), nil
}

// runNameMaxLength mirrors the cap on RunIdentifier.name in flyteidl2/common/identifier.proto.
const runNameMaxLength = 30

// validateRunName rejects run names that cannot be used verbatim in the k8s object names
// derived from them: the TaskAction CR is named "<run name>-<action name>", and k8s plugins
// build DNS-1035 labels (Services, child pod names) from that, so the run name itself must
// be a valid DNS-1035 label. Server-generated names always satisfy this.
func validateRunName(name string) error {
	if len(name) > runNameMaxLength {
		return connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("invalid run name %q: must be no more than %d characters", name, runNameMaxLength))
	}
	if errs := validation.IsDNS1035Label(name); len(errs) > 0 {
		return connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("invalid run name %q: %s", name, strings.Join(errs, "; ")))
	}
	return nil
}

// validateRunMetadata checks metadata copied to TaskActions. The controller
// uses flyte.org labels to track state, including labels set after creation.
func validateRunMetadata(labels, annotations map[string]string) error {
	for key, value := range labels {
		if strings.HasPrefix(key, "flyte.org/") {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("label %q is reserved for Flyte", key))
		}
		if errs := content.IsLabelKey(key); len(errs) > 0 {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid label key %q: %s", key, strings.Join(errs, "; ")))
		}
		if errs := content.IsLabelValue(value); len(errs) > 0 {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid value for labels[%q]: %s", key, strings.Join(errs, "; ")))
		}
	}
	if errs := apivalidation.ValidateAnnotations(annotations, field.NewPath("annotations")); len(errs) > 0 {
		return connect.NewError(connect.CodeInvalidArgument, errs.ToAggregate())
	}
	return nil
}

// validatePodTemplateName checks that a run-scoped pod template name is a valid
// Kubernetes object name. PodTemplates are named by the DNS-1123 subdomain rule,
// so a name that fails it cannot match any template. Empty means no template.
func validatePodTemplateName(name string) error {
	if name == "" {
		return nil
	}

	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid pod template name %q: %s", name, strings.Join(errs, "; ")))
	}

	return nil
}

// validateProjectExists checks that the given project ID exists by calling the ProjectService.
func validateProjectExists(ctx context.Context, projectClient projectconnect.ProjectServiceClient, projectID string) error {
	if _, err := projectClient.GetProject(ctx, connect.NewRequest(&project.GetProjectRequest{
		Id: projectID,
	})); err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return connect.NewError(connect.CodeNotFound, fmt.Errorf("project %q not found", projectID))
		}
		if connect.CodeOf(err) == connect.CodeInvalidArgument {
			return err
		}
		logger.Errorf(ctx, "Failed to validate project %q: %v", projectID, err)
		return connect.NewError(connect.CodeInternal, fmt.Errorf("failed to validate project: %w", err))
	}
	return nil
}
