package daemonserver

import "net/http"

// isClosed reports whether Close has been called.
func (l *memListener) isClosed() bool {
	select {
	case <-l.closed:
		return true
	default:
		return false
	}
}

// client returns an HTTP client whose every request reaches this listener.
func (l *memListener) client() *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: l.DialContext}}
}
