package common

import (
	"io"
	"net/http"
	"strings"
)

// LogClose closes c and logs any error at warn level with the supplied label
// for context. Intended for `defer common.LogClose("label", c)` patterns where
// the close error is diagnostic rather than control-flow. Prefer a named
// helper below when one exists; this is the fallback for arbitrary closers.
func LogClose(label string, c io.Closer) {
	if err := c.Close(); err != nil {
		Log.Warnf("closing %s: %v", label, err)
	}
}

// CloseBody closes an HTTP response body and logs any error. Safe to call
// via `defer common.CloseBody(resp)` after a successful http.Client.Do.
func CloseBody(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	LogClose("response body", resp.Body)
}

// ErrorDetail returns the start of an error response's body, for messages.
func ErrorDetail(resp *http.Response) string {
	b, err := io.ReadAll(io.LimitReader(resp.Body, 512))
	if err != nil {
		return "(the body couldn't be read: " + err.Error() + ")"
	}
	return strings.TrimSpace(string(b))
}
