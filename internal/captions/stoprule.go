package captions

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/dirstral/dir2mcp/internal/model"
)

// BadRequestStopAfter is the number of HTTP 400 failures in a row, with no
// success between them, that stops the caption step for the rest of the run
// (SPEC §8.11.6).
const BadRequestStopAfter = 10

// StopRule is the stop rule of SPEC §8.11.6 for one run: a failure
// that every later request will probably repeat stops the caption step, so
// the daemon does not send one failing request for each shot of the corpus.
// The zero value is ready. It is safe for concurrent use.
type StopRule struct {
	mu          sync.Mutex
	stopped     bool
	badRequests int
}

// Stopped reports whether the rule stopped the step.
func (r *StopRule) Stopped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped
}

// Observe records the result of one request. It returns the cause when this
// result stops the step, and nil otherwise (also when the step stopped
// before).
//
//   - An authentication error, or a status of 401, 403 or 404, stops the step
//     at once: a wrong key, or a model that the endpoint does not serve.
//   - A status of 400 stops it only after BadRequestStopAfter of them
//     in a row. A success, or a provider error with another status, breaks
//     the row.
//   - A failure before the request (a frame decode, an image over the bound)
//     or with no HTTP status (a transport error) is not a provider answer and
//     changes nothing.
func (r *StopRule) Observe(err error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return nil
	}
	if err == nil {
		r.badRequests = 0
		return nil
	}
	var pe *model.ProviderError
	if !errors.As(err, &pe) {
		return nil
	}
	switch {
	case stopsAtOnce(pe):
		r.stopped = true
		return err
	case pe.StatusCode == 0:
		// No HTTP status: the request got no answer (a transport error) or
		// was never sent (the adapter refused it). That is not a provider
		// answer, so it neither adds to nor breaks a row of 400s.
		return nil
	case pe.StatusCode == 400:
		r.badRequests++
		if r.badRequests >= BadRequestStopAfter {
			r.stopped = true
			return fmt.Errorf("%d requests in a row failed with status 400: %w", r.badRequests, err)
		}
	default:
		r.badRequests = 0
	}
	return nil
}

// stopsAtOnce reports whether a provider error stops the step at once.
func stopsAtOnce(pe *model.ProviderError) bool {
	switch pe.StatusCode {
	case 401, 403, 404:
		return true
	}
	return strings.HasSuffix(strings.ToUpper(strings.TrimSpace(pe.Code)), "_AUTH")
}
