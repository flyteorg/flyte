package cache

import (
	"context"
	"net"

	"github.com/redis/go-redis/v9"

	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
)

type redisErrorLoggingHook struct{}

func (redisErrorLoggingHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := next(ctx, network, addr)
		logRedisError(ctx, "dial", err)
		return conn, err
	}
}

func (redisErrorLoggingHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		logRedisError(ctx, cmd.Name(), err)
		return err
	}
}

func (redisErrorLoggingHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		err := next(ctx, cmds)
		logRedisError(ctx, "pipeline", err)
		return err
	}
}

func logRedisError(ctx context.Context, command string, err error) {
	if err != nil && err != redis.Nil {
		logger.Errorf(ctx, "redis command %q failed: %v", command, err)
	}
}
