package protocol

import (
	"context"
	"errors"
	"fmt"
	"net"
)

// BackendTransportError reports a failed request to a served backend with no
// URL text. label names the step, for example "onscreen_text" or "faces". A
// *url.Error repeats the request URL, and its cause can repeat a Location
// header; a base_url or a Location can carry a token. Only the
// classifications that an operator needs stay: cancellation, an expired
// bound, and a network error (its text names the operation and the address,
// never a query).
func BackendTransportError(label string, err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%s: backend request cancelled: %w", label, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s: backend request timed out: %w", label, context.DeadlineExceeded)
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return fmt.Errorf("%s: backend request: %s: %s", label, opErr.Op, opErr.Err)
	}
	return fmt.Errorf("%s: backend request failed in transport", label)
}
