package synopsis

import (
	"context"
	"errors"
	"net/url"

	"github.com/dirstral/dir2mcp/internal/model"
)

// emptyAnswerMessage is the message of the chat adapters for an answer with
// no text.
const emptyAnswerMessage = "generation response had empty content"

// IsEmptyAnswer reports whether a chat adapter refused an answer only because
// it had no text. For the synopsis an empty answer is an answer: it gives an
// empty record (SPEC §8.13.4 rule 1), and it is stored so it is not asked
// again.
func IsEmptyAnswer(err error) bool {
	var pe *model.ProviderError
	return errors.As(err, &pe) && pe.StatusCode == 200 && pe.Message == emptyAnswerMessage
}

// TransportFailureText returns the text of a failure that is a transport
// error and not a provider error, with no URL text, and true. A *url.Error
// repeats the request URL, and a base_url can carry a token, so only the
// class of the failure is kept. For any other error it returns "" and false.
func TransportFailureText(err error) (string, bool) {
	var pe *model.ProviderError
	var ue *url.Error
	if errors.As(err, &pe) || !errors.As(err, &ue) {
		return "", false
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "chat request timed out", true
	case errors.Is(err, context.Canceled):
		return "chat request cancelled", true
	}
	return "chat request failed: transport error", true
}
