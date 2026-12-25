package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// pullErrorClasses maps what the Docker daemon says about a failed pull to the
// few messages the Web UI shows. The order matters: the first match wins.
var pullErrorClasses = []struct {
	message string
	signs   []string
}{
	{
		"the Docker host has no disk space left",
		[]string{"no space left on device", "disk quota exceeded"},
	},
	{
		"the registry refused the request: authentication failed or rate limit reached",
		[]string{"toomanyrequests", "too many requests", "rate limit", "unauthorized", "authentication required"},
	},
	// A local permission problem, which must not read as the registry's refusal.
	{
		"the Docker host refused the operation: permission denied",
		[]string{"permission denied", "operation not permitted", "read-only file system"},
	},
	{
		"the image was not found, or the registry gives no access to it",
		[]string{
			"manifest unknown", "name unknown", "not found", "repository does not exist", "invalid reference format",
			// The registry's own wordings of "denied".
			"pull access denied", "requested access to the resource is denied", "access forbidden",
			"denied: denied", "error from registry: denied", `": denied`,
		},
	},
	{
		"network error or timeout while reaching the registry or the Docker daemon",
		[]string{
			"timeout", "timed out", "deadline exceeded", "dial ", "connection refused", "connection reset",
			"no such host", "unreachable", "no route to host", "tls:", "x509:", "unexpected eof",
			"proxyconnect", "cannot connect",
		},
	},
}

// pullErrorMessage is the pull failure as shown to Web UI users, viewers
// included. The daemon's text can carry signed URLs, host paths and proxy
// addresses, so none of it is passed on: the service log has it.
func pullErrorMessage(image string, err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("the pull did not finish within %d minutes", int(imagePullTimeout.Minutes()))
	}
	// The image name is the admin's own text and must not decide the class.
	text := strings.ToLower(strings.ReplaceAll(err.Error(), image, ""))
	for _, class := range pullErrorClasses {
		for _, sign := range class.signs {
			if strings.Contains(text, sign) {
				return class.message
			}
		}
	}
	return "the pull failed; see the supervisor log for the reason"
}
