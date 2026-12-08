package requestvalidation

import (
	"context"
	"errors"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"

	_ "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/actions"
	_ "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/app"
	_ "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/auth"
	_ "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/cacheservice/v2"
	_ "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/cluster"
	_ "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/dataproxy"
	_ "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/project"
	_ "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/secret"
	_ "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/settings"
	_ "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/trigger"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
)

func TestInterceptor_LogsButNeverRejects(t *testing.T) {
	called := false
	next := connect.UnaryFunc(func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) {
		called = true
		return nil, nil
	})

	_, err := Interceptor()(next)(context.Background(), connect.NewRequest(&workflow.CreateRunRequest{}))
	require.NoError(t, err)
	assert.True(t, called)
}

func TestRulesAreEnforcedByProtovalidate(t *testing.T) {
	err := protovalidate.Validate(&workflow.CreateRunRequest{})
	var verr *protovalidate.ValidationError
	require.ErrorAs(t, err, &verr)
	assert.Contains(t, err.Error(), "task")
}

// Every rule must compile with this protovalidate version; otherwise every
// request of that type would only log a compilation error.
func TestAllFlyteMessageRulesCompile(t *testing.T) {
	n := 0
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		if !strings.HasPrefix(string(fd.Package()), "flyteidl2.") {
			return true
		}
		for i := 0; i < fd.Messages().Len(); i++ {
			md := fd.Messages().Get(i)
			n++
			err := protovalidate.Validate(dynamicpb.NewMessage(md))
			var cerr *protovalidate.CompilationError
			var rerr *protovalidate.RuntimeError
			assert.False(t, errors.As(err, &cerr) || errors.As(err, &rerr), "%s: %v", md.FullName(), err)
		}
		return true
	})
	assert.Greater(t, n, 100)
}
