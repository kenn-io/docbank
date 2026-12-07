package api

import "context"

// SetAfterRouteMutation installs a hook after a move or restore commits and
// before its handler builds the response. Install it before serving requests.
func SetAfterRouteMutation(g *OperationGate, hook func()) {
	g.afterRouteMutation = hook
}

func SetAfterUploadVerification(g *OperationGate, hook func()) {
	g.afterUploadVerification = hook
}

func SetBeforeUploadVerification(g *OperationGate, hook func()) {
	g.beforeUploadVerification = hook
}

// SetBeforeStreamIngest installs a hook that runs once a bulk ingest stream
// has answered and before it scans, with the context its work runs under.
func SetBeforeStreamIngest(g *OperationGate, hook func(context.Context)) {
	g.beforeStreamIngest = hook
}
