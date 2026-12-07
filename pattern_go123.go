//go:build go1.23

package fixroom

import "net/http"

// requestPattern is the http.ServeMux pattern that matched r, if any.
// http.Request.Pattern exists from Go 1.23; ServeMux sets it on the request
// it was handed, so the middleware reads it after the handler ran.
func requestPattern(r *http.Request) string { return r.Pattern }
