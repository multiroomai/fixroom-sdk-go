//go:build !go1.23

package fixroom

import "net/http"

// requestPattern is empty before Go 1.23, which has no http.Request.Pattern;
// WithRoute names routes there.
func requestPattern(*http.Request) string { return "" }
