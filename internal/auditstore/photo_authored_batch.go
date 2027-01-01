package auditstore

// AnyArgs converts query arguments for a variadic database call.
func AnyArgs[T any](values []T) []any {
	args := make([]any, len(values))
	for i, value := range values {
		args[i] = value
	}
	return args
}
