// Package requestvalidation checks requests against the buf.validate rules in
// their protos. The generated Validate() methods come from protoc-gen-validate
// and ignore those rules.
package requestvalidation

import (
	"context"
	"errors"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/attribute"
	"google.golang.org/protobuf/proto"

	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
)

const violationMetric = "flyte.request_validation_violation"

// Interceptor logs and counts requests that break their buf.validate rules.
// It never rejects a request.
func Interceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if msg, ok := req.Any().(proto.Message); ok {
				if err := protovalidate.Validate(msg); err != nil {
					report(ctx, req.Spec().Procedure, err)
				}
			}
			return next(ctx, req)
		}
	}
}

func report(ctx context.Context, procedure string, err error) {
	logger.Warnf(ctx, "request to %s breaks its proto validation rules: %v", procedure, err)
	field := "unknown"
	var verr *protovalidate.ValidationError
	if errors.As(err, &verr) && len(verr.Violations) > 0 {
		field = protovalidate.FieldPathString(verr.Violations[0].Proto.GetField())
	}
	sentry.NewMeter(ctx).Count(violationMetric, 1, sentry.WithAttributes(
		attribute.String("procedure", procedure),
		attribute.String("field", field),
	))
}
