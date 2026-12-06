package proxmox

import (
	"errors"
	"fmt"

	"github.com/opsorch/opsorch-core/orcherr"
)

// BadRequest returns an error OpsOrch Core answers with HTTP 400, for
// queries that cannot succeed as written (unknown metric, bad regex, ...).
func BadRequest(format string, args ...any) error {
	return orcherr.New("bad_request", fmt.Sprintf(format, args...), nil)
}

// RPCError is the error object of the plugin protocol, which Core v0.5+
// decodes as {"code": "...", "message": "..."}. A code of bad_request or
// not_found sets the HTTP status; anything else becomes a 502.
type RPCError struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

// ToRPCError converts a provider error for the plugin protocol, keeping the
// OpsOrch error code when there is one.
func ToRPCError(err error) *RPCError {
	var oe orcherr.OpsOrchError
	if errors.As(err, &oe) {
		msg := oe.Message
		if oe.Err != nil {
			msg += ": " + oe.Err.Error()
		}
		return &RPCError{Code: oe.Code, Message: msg}
	}
	return &RPCError{Message: err.Error()}
}
