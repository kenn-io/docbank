package api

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

// SetPhotoStackGroupLimits shrinks the explicit-ID grouping bounds and returns
// the function that restores them. Call it before building the server, from a
// test that is not parallel.
func SetPhotoStackGroupLimits(maxIDs int, bodyBytes int64) (restore func()) {
	oldIDs, oldBytes := photoStackGroupMaxIDs, photoStackGroupBodyBytes
	photoStackGroupMaxIDs, photoStackGroupBodyBytes = maxIDs, bodyBytes
	return func() { photoStackGroupMaxIDs, photoStackGroupBodyBytes = oldIDs, oldBytes }
}

// PhotoStackGroupLimits reports the production bounds.
func PhotoStackGroupLimits() (maxIDs int, bodyBytes int64) {
	return photoStackGroupMaxIDs, photoStackGroupBodyBytes
}
