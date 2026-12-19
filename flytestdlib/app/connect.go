package app

import (
	"connectrpc.com/connect"
	"connectrpc.com/validate"
)

// ConnectHandlerOptions validates incoming RPCs after the service's interceptors
// so tracing and metrics also capture rejected requests.
func ConnectHandlerOptions(interceptors ...connect.Interceptor) connect.HandlerOption {
	return connect.WithHandlerOptions(
		connect.WithInterceptors(interceptors...),
		connect.WithInterceptors(validate.NewInterceptor()),
	)
}
