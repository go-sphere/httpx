package httpx

// ErrorHandler renders err into the response using the framework-neutral
// Context. Every adapter accepts it under the same name, WithErrorHandler, so
// applications can share one error-rendering implementation across all
// supported frameworks. Adapters whose framework has an error handler of its
// own also offer WithNativeErrorHandler for that shape.
type ErrorHandler func(Context, error)

// DefaultErrorHandler writes the standard {success, code, message} error body
// produced by RenderError. Each adapter's own default handler, installed when
// no handler is configured, writes the same body in its framework's shape.
func DefaultErrorHandler(ctx Context, err error) {
	status, body := RenderError(err)
	// JSON keeps a Content-Type already set, which would be the abandoned
	// response's.
	ctx.SetHeader("Content-Type", "application/json; charset=utf-8")
	_ = ctx.JSON(status, body)
}
