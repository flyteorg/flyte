package storage

import (
	"context"
	"errors"
	"os"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	stdErrs "github.com/flyteorg/flyte/v2/flytestdlib/errors"
	flytemetrics "github.com/flyteorg/flyte/v2/flytestdlib/metrics"
	"github.com/flyteorg/stow"
)

var (
	ErrExceedsLimit       stdErrs.ErrorCode = "LIMIT_EXCEEDED"
	ErrFailedToWriteCache stdErrs.ErrorCode = "CACHE_WRITE_FAILED"
)

const (
	genericFailureTypeLabel = "Generic"
)

// IsNotFound gets a value indicating whether the underlying error is a Not Found error.
func IsNotFound(err error) bool {
	// errors.Is follows both pkg/errors and %w wrapping, errors.Cause only follows the former.
	if errors.Is(err, os.ErrNotExist) {
		return true
	}

	if stdErrs.IsCausedByError(err, stow.ErrNotFound) {
		return true
	}

	if status.Code(err) == codes.NotFound {
		return true
	}

	return false
}

// IsExists gets a value indicating whether the underlying error is "already exists" error.
func IsExists(err error) bool {
	return errors.Is(err, os.ErrExist)
}

// IsExceedsLimit gets a value indicating whether the root cause of error is a "limit exceeded" error.
func IsExceedsLimit(err error) bool {
	return stdErrs.IsCausedBy(err, ErrExceedsLimit)
}

func IsFailedWriteToCache(err error) bool {
	return stdErrs.IsCausedBy(err, ErrFailedToWriteCache)
}

func MapStrings(mapper func(string) string, strings ...string) []string {
	if strings == nil {
		return []string{}
	}

	for i, str := range strings {
		strings[i] = mapper(str)
	}

	return strings
}

// MergeMaps merges all src maps into dst in order.
func MergeMaps(dst map[string]string, src ...map[string]string) {
	for _, m := range src {
		for k, v := range m {
			dst[k] = v
		}
	}
}

func incFailureCounterForError(ctx context.Context, counter flytemetrics.LabeledCounter, err error) {
	errCode, found := stdErrs.GetErrorCode(err)
	if found {
		counter.Inc(context.WithValue(ctx, FailureTypeLabel, errCode))
	} else {
		counter.Inc(context.WithValue(ctx, FailureTypeLabel, genericFailureTypeLabel))
	}
}
