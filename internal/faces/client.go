package faces

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/dirstral/dir2mcp/internal/protocol"
)

// MaxResponseBytes bounds the /faces response that the daemon reads (SPEC
// §8.14.4). With one keyframe every few seconds and a few faces on each, an
// hour of video is far below the bound.
const MaxResponseBytes = 16 << 20

// Client is the served engine (SPEC §8.14.3): POST {base_url}/faces.
type Client struct {
	endpoint string
	client   *http.Client
}

// NewClient builds a served client. Like the other served clients it carries
// no client-level timeout: the per-video bound arrives on the context (SPEC
// §8.14.3, the same rules as §8.10.3).
//
// The privacy rule of SPEC §8.14.8 keeps the media, the frames and the face
// boxes on the host of base_url, so the client:
//   - never follows a redirect: a 3xx is a status other than 200, so it is a
//     failure (§8.14.7), and the request never moves to the host of a
//     Location header;
//   - never uses an HTTP proxy from the environment: the boxes of the
//     response would pass through the proxy host.
func NewClient(baseURL string) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &Client{
		endpoint: Endpoint(baseURL),
		client:   &http.Client{Transport: transport, CheckRedirect: protocol.RefuseRedirect},
	}
}

// Endpoint appends /faces to the PATH of base_url and keeps its query, so
// http://host:8766?token=abc becomes http://host:8766/faces?token=abc. A
// base_url that does not parse (config validation rejects it) falls back to
// the plain join.
func Endpoint(baseURL string) string {
	raw := strings.TrimSpace(baseURL)
	u, err := url.Parse(raw)
	if err != nil {
		return strings.TrimRight(raw, "/") + "/faces"
	}
	return u.JoinPath("faces").String()
}

// request is the wire shape of the request body (SPEC §8.14.3).
type request struct {
	Path        string `json:"path"`
	TimesMS     []int  `json:"times_ms"`
	ImageHeight int    `json:"image_height"`
}

// Detect asks the backend for the faces of the keyframes of the video at
// absPath. It returns the normalized form of the response (SPEC §8.14.4). A
// failure is one of SPEC §8.14.7: transport, a status other than 200, a body
// over the bound, or a body that does not decode. No error repeats the
// response body or the request URL.
func (c *Client) Detect(ctx context.Context, absPath string, times []int, imageHeight int) (Response, error) {
	if times == nil {
		times = []int{}
	}
	payload, err := json.Marshal(request{Path: absPath, TimesMS: times, ImageHeight: imageHeight})
	if err != nil {
		return Response{}, fmt.Errorf("faces: marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return Response{}, fmt.Errorf("faces: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return Response{}, protocol.BackendTransportError("faces", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// No body echo: a backend error can hold local paths (SPEC §8.9.3).
		return Response{}, fmt.Errorf("faces: backend returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return Response{}, protocol.BackendTransportError("faces", err)
	}
	if len(body) > MaxResponseBytes {
		return Response{}, fmt.Errorf("faces: response larger than %d bytes", MaxResponseBytes)
	}
	return Normalize(body, times)
}
