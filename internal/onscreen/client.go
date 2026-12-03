package onscreen

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/dirstral/dir2mcp/internal/protocol"
)

// MaxResponseBytes bounds the /ocr response that the daemon reads (SPEC
// §8.12.4). At one frame every 2 seconds, an hour of dense on-screen text is
// a few MiB, so the bound covers several hours.
const MaxResponseBytes = 16 << 20

// Client is the served engine (SPEC §8.12.4): POST {base_url}/ocr.
type Client struct {
	endpoint string
	client   *http.Client
}

// NewClient builds a served client. Like the recognition and shots clients it
// carries no client-level timeout: the per-video bound arrives on the context
// (SPEC §8.12.4, the same rules as §8.10.3). It never follows a redirect: the
// request body names a local media path, and a 3xx is a status other than
// 200, so it is a failure (§8.12.8).
func NewClient(baseURL string) *Client {
	return &Client{endpoint: Endpoint(baseURL), client: &http.Client{CheckRedirect: protocol.RefuseRedirect}}
}

// Endpoint appends /ocr to the PATH of base_url and keeps its query, so
// http://host:8766?token=abc becomes http://host:8766/ocr?token=abc. A
// base_url that does not parse (config validation rejects it) falls back to
// the plain join.
func Endpoint(baseURL string) string {
	raw := strings.TrimSpace(baseURL)
	u, err := url.Parse(raw)
	if err != nil {
		return strings.TrimRight(raw, "/") + "/ocr"
	}
	return u.JoinPath("ocr").String()
}

// transportError reports a failed request with no URL text. A *url.Error
// repeats the request URL, and its cause can repeat a Location header; a
// base_url or a Location can carry a token. Only the classifications that an
// operator needs stay: cancellation, an expired bound, and a network error
// (its text names the operation and the address, never a query).
func transportError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("onscreen_text: backend request cancelled: %w", context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("onscreen_text: backend request timed out: %w", context.DeadlineExceeded)
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return fmt.Errorf("onscreen_text: backend request: %s: %s", opErr.Op, opErr.Err)
	}
	return errors.New("onscreen_text: backend request failed in transport")
}

// Response is one successful response: the engine identity and the body as
// the backend returned it. The body is stored as is, and the parse rules run
// on it each time the representation is built.
type Response struct {
	Engine Engine
	Body   []byte
}

// request is the wire shape of the request body (SPEC §8.12.4).
type request struct {
	Path        string `json:"path"`
	TimesMS     []int  `json:"times_ms"`
	ImageHeight int    `json:"image_height"`
}

// Read asks the backend for the text of the frames of the video at absPath at
// the sample times. A failure is one of SPEC §8.12.8: transport, a status
// other than 200, a body over the bound, or a body that does not decode. No
// error repeats the response body or the request URL.
func (c *Client) Read(ctx context.Context, absPath string, times []int, imageHeight int) (Response, error) {
	if times == nil {
		times = []int{}
	}
	payload, err := json.Marshal(request{Path: absPath, TimesMS: times, ImageHeight: imageHeight})
	if err != nil {
		return Response{}, fmt.Errorf("onscreen_text: marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return Response{}, fmt.Errorf("onscreen_text: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return Response{}, transportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// No body echo: a backend error can hold local paths (SPEC §8.9.3).
		return Response{}, fmt.Errorf("onscreen_text: backend returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return Response{}, fmt.Errorf("onscreen_text: read response: %w", err)
	}
	if len(body) > MaxResponseBytes {
		return Response{}, fmt.Errorf("onscreen_text: response larger than %d bytes", MaxResponseBytes)
	}
	engine, _, err := decodeEnvelope(body)
	if err != nil {
		return Response{}, err
	}
	return Response{Engine: engine, Body: body}, nil
}
