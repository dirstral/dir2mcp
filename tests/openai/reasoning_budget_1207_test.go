package tests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/openai"
)

// SPEC §8.1.11 (spec 0.110.0, dir2mcp #1207): a reasoning ("thinking") model
// behind an OpenAI-compatible endpoint spends part of the completion cap on
// hidden reasoning. With a short cap the answer comes back empty, so HyDE
// failed on every question and some ask answers were empty. The client sends
// the profile's reasoning effort, uses the profile's default budget, adds the
// profile's reasoning allowance to every cap, drops a refused effort once, and
// says clearly when the budget ran out. These tests pin the wire.

// effortRequest is what one request carried that these tests care about.
type effortRequest struct {
	keys        []string // the top-level body keys, sorted
	hasEffort   bool
	effort      any // the decoded reasoning_effort value, to check its JSON type
	capField    string
	capValue    int
	model       string
	temperature bool
}

// effortServer is a fake /chat/completions. reply decides the response to
// each request from what it carried.
type effortServer struct {
	mu    sync.Mutex
	reqs  []effortRequest
	reply func(r effortRequest) (status int, body string)
}

func (s *effortServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		r := effortRequest{}
		for k := range body {
			r.keys = append(r.keys, k)
		}
		sort.Strings(r.keys)
		r.effort, r.hasEffort = body["reasoning_effort"]
		for _, name := range []string{"max_completion_tokens", "max_tokens"} {
			if v, ok := body[name].(float64); ok {
				r.capField, r.capValue = name, int(v)
			}
		}
		r.model, _ = body["model"].(string)
		_, r.temperature = body["temperature"]
		s.mu.Lock()
		s.reqs = append(s.reqs, r)
		reply := s.reply
		s.mu.Unlock()

		status, out := http.StatusOK, `{"choices":[{"message":{"content":"grounded answer"},"finish_reason":"stop"}]}`
		if reply != nil {
			status, out = reply(r)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(out))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (s *effortServer) requests() []effortRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]effortRequest(nil), s.reqs...)
}

// newEffortClient builds a client against srv with fast retries.
func newEffortClient(srv *httptest.Server) *openai.Client {
	c := openai.NewClient(srv.URL+"/v1", "k")
	c.MaxRetries = 0
	return c
}

// warnRecorder collects the warnings a client logs.
type warnRecorder struct {
	mu   sync.Mutex
	msgs []string
}

func (w *warnRecorder) warnf(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.msgs = append(w.msgs, fmt.Sprintf(format, args...))
}

func (w *warnRecorder) all() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.msgs...)
}

// With no key set, the request is the request of earlier versions: no
// reasoning_effort field, the default cap 4096 and a per-call cap unchanged.
func TestReasoningBudget1207_UnsetKeepsTodaysRequest(t *testing.T) {
	s := &effortServer{}
	c := newEffortClient(s.start(t))
	if _, err := c.Generate(context.Background(), "q"); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if _, err := c.GenerateWithMaxTokens(context.Background(), "q", 256); err != nil {
		t.Fatalf("GenerateWithMaxTokens: %v", err)
	}
	reqs := s.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	want := []string{"max_completion_tokens", "messages", "model", "temperature"}
	for i, r := range reqs {
		if r.hasEffort {
			t.Fatalf("request %d carried reasoning_effort with no key set", i)
		}
		if strings.Join(r.keys, ",") != strings.Join(want, ",") {
			t.Fatalf("request %d keys = %v, want exactly %v (byte-for-byte as before)", i, r.keys, want)
		}
	}
	if reqs[0].capValue != 4096 || reqs[1].capValue != 256 {
		t.Fatalf("caps = %d, %d; want 4096 (default) and 256 (per-call)", reqs[0].capValue, reqs[1].capValue)
	}
}

// A configured effort goes on every completion, verbatim, as a JSON string.
func TestReasoningBudget1207_EffortSentVerbatimAsString(t *testing.T) {
	for _, effort := range []string{"none", "low", "xhigh", "50"} {
		t.Run(effort, func(t *testing.T) {
			s := &effortServer{}
			c := newEffortClient(s.start(t))
			c.ReasoningEffort = effort
			if _, err := c.Generate(context.Background(), "q"); err != nil {
				t.Fatalf("Generate: %v", err)
			}
			if _, err := c.GenerateWithMaxTokens(context.Background(), "q", 256); err != nil {
				t.Fatalf("GenerateWithMaxTokens: %v", err)
			}
			for i, r := range s.requests() {
				got, isString := r.effort.(string)
				if !r.hasEffort || !isString || got != effort {
					t.Fatalf("request %d reasoning_effort = %#v, want the JSON string %q", i, r.effort, effort)
				}
			}
		})
	}
}

// chat_max_tokens is the budget of a completion with no cap of its own. It
// does not change a per-call cap.
func TestReasoningBudget1207_DefaultBudgetFromProfile(t *testing.T) {
	s := &effortServer{}
	c := newEffortClient(s.start(t))
	c.GenerationMaxTokens = 8192
	if _, err := c.Generate(context.Background(), "q"); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if _, err := c.GenerateWithMaxTokens(context.Background(), "q", 256); err != nil {
		t.Fatalf("GenerateWithMaxTokens: %v", err)
	}
	reqs := s.requests()
	if reqs[0].capValue != 8192 || reqs[1].capValue != 256 {
		t.Fatalf("caps = %d, %d; want 8192 (chat_max_tokens) and 256 (per-call, unchanged)", reqs[0].capValue, reqs[1].capValue)
	}
}

// chat_reasoning_tokens is added to every cap: the default budget and a
// per-call cap such as HyDE's 256.
func TestReasoningBudget1207_AllowanceAddedToEveryCap(t *testing.T) {
	s := &effortServer{}
	c := newEffortClient(s.start(t))
	c.ReasoningTokens = 4096
	if _, err := c.Generate(context.Background(), "q"); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if _, err := c.GenerateWithMaxTokens(context.Background(), "q", 256); err != nil {
		t.Fatalf("GenerateWithMaxTokens: %v", err)
	}
	c.GenerationMaxTokens = 1000
	if _, err := c.Generate(context.Background(), "q"); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	reqs := s.requests()
	got := []int{reqs[0].capValue, reqs[1].capValue, reqs[2].capValue}
	want := []int{8192, 4352, 5096}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("caps = %v, want %v (4096+4096, 256+4096, 1000+4096)", got, want)
		}
	}
}

// The allowance rides the #958 cap fallback: a server that refuses the modern
// spelling gets the same cap under the legacy one.
func TestReasoningBudget1207_AllowanceKeptOnLegacyCapFallback(t *testing.T) {
	s := &effortServer{reply: func(r effortRequest) (int, string) {
		if r.capField == "max_completion_tokens" {
			return http.StatusBadRequest, `{"error":{"message":"Unsupported parameter: 'max_completion_tokens'","param":"max_completion_tokens"}}`
		}
		return http.StatusOK, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`
	}}
	c := newEffortClient(s.start(t))
	c.ReasoningTokens = 1000
	if _, err := c.GenerateWithMaxTokens(context.Background(), "q", 256); err != nil {
		t.Fatalf("GenerateWithMaxTokens: %v", err)
	}
	reqs := s.requests()
	if len(reqs) != 2 || reqs[1].capField != "max_tokens" || reqs[1].capValue != 1256 {
		t.Fatalf("requests = %+v, want a legacy max_tokens retry with 1256", reqs)
	}
}

// refuseEffort answers 400 to any request that carries reasoning_effort, the
// way a server that does not know the field does.
func refuseEffort(body string) func(r effortRequest) (int, string) {
	return func(r effortRequest) (int, string) {
		if r.hasEffort {
			return http.StatusBadRequest, body
		}
		return http.StatusOK, `{"choices":[{"message":{"content":"grounded answer"},"finish_reason":"stop"}]}`
	}
}

// A server that refuses the field by name gets one retry without it. The
// refusal is remembered for the endpoint, model and value, also by a fresh client
// (the annotate tool builds one per call), and gives exactly one warning,
// which names the profile and the parameter and never the error body.
func TestReasoningBudget1207_RefusedEffortRetriesOnceAndWarnsOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"structured", `{"error":{"message":"Unrecognized request argument supplied: reasoning_effort ECHOED-PROMPT","type":"invalid_request_error","param":"reasoning_effort","code":"unknown_parameter"}}`},
		{"prose", `{"error":{"message":"Unsupported parameter: 'reasoning_effort' is not supported with this model. ECHOED-PROMPT"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) { checkRefusedEffort(t, tc.body) })
	}
}

// refusedEffortClient builds a client for the refusal cases.
func refusedEffortClient(srv *httptest.Server, warns *warnRecorder) *openai.Client {
	c := newEffortClient(srv)
	c.ReasoningEffort = "none"
	c.ProfileName = "thinker"
	c.Warnf = warns.warnf
	return c
}

// checkRefusedEffort runs one refusal case against a server that answers a
// request with reasoning_effort with body.
func checkRefusedEffort(t *testing.T, body string) {
	t.Helper()
	s := &effortServer{reply: refuseEffort(body)}
	srv := s.start(t)
	warns := &warnRecorder{}
	c := refusedEffortClient(srv, warns)
	got, err := c.Generate(context.Background(), "q")
	if err != nil || got != "grounded answer" {
		t.Fatalf("a refused effort must not fail the call: %q, %v", got, err)
	}
	reqs := s.requests()
	if len(reqs) != 2 || !reqs[0].hasEffort || reqs[1].hasEffort {
		t.Fatalf("wire = %+v, want [with-effort without-effort]", reqs)
	}
	if _, err := c.Generate(context.Background(), "again"); err != nil {
		t.Fatalf("second Generate: %v", err)
	}
	// A fresh client against the same endpoint and model: no probe.
	if _, err := refusedEffortClient(srv, warns).GenerateWithMaxTokens(context.Background(), "q", 256); err != nil {
		t.Fatalf("fresh client: %v", err)
	}
	reqs = s.requests()
	if len(reqs) != 4 || reqs[2].hasEffort || reqs[3].hasEffort {
		t.Fatalf("after a refusal no request may carry the field again, got %+v", reqs)
	}
	assertOneRefusalWarning(t, warns.all())
}

// assertOneRefusalWarning checks that exactly one warning was logged, that it
// names the profile, the parameter and the value, and that it does not carry
// the error body.
func assertOneRefusalWarning(t *testing.T, msgs []string) {
	t.Helper()
	if len(msgs) != 1 {
		t.Fatalf("warnings = %q, want exactly one", msgs)
	}
	for _, want := range []string{`"thinker"`, "reasoning_effort", `"none"`} {
		if !strings.Contains(msgs[0], want) {
			t.Fatalf("warning %q must name %s", msgs[0], want)
		}
	}
	if strings.Contains(msgs[0], "ECHOED-PROMPT") {
		t.Fatalf("the warning must not carry the error body: %q", msgs[0])
	}
}

// A server can refuse one value and accept another (SPEC §8.1.11). The
// refusal is remembered for the endpoint, model AND value, so another profile
// with an accepted value on the same endpoint and model still sends it, and a
// second refused value gives its own warning.
func TestReasoningBudget1207_RefusalIsPerValue(t *testing.T) {
	s := &effortServer{reply: func(r effortRequest) (int, string) {
		if r.hasEffort && r.effort != "low" {
			return http.StatusBadRequest, `{"error":{"message":"Unsupported value: 'reasoning_effort' does not support this value with this model.","param":"reasoning_effort","code":"unsupported_value"}}`
		}
		return http.StatusOK, `{"choices":[{"message":{"content":"grounded answer"},"finish_reason":"stop"}]}`
	}}
	srv := s.start(t)
	warns := &warnRecorder{}
	client := func(effort string) *openai.Client {
		c := refusedEffortClient(srv, warns)
		c.ReasoningEffort = effort
		return c
	}
	for _, effort := range []string{"high", "high", "low", "xhigh"} {
		if _, err := client(effort).Generate(context.Background(), "q"); err != nil {
			t.Fatalf("effort %q: %v", effort, err)
		}
	}
	var sent []any
	for _, r := range s.requests() {
		sent = append(sent, r.effort)
	}
	// high: probe, retry; high again: no probe; low: sent and accepted; xhigh:
	// probe, retry.
	want := []any{"high", nil, nil, "low", "xhigh", nil}
	if fmt.Sprint(sent) != fmt.Sprint(want) {
		t.Fatalf("reasoning_effort per request = %v, want %v", sent, want)
	}
	msgs := warns.all()
	if len(msgs) != 2 || !strings.Contains(msgs[0], `"high"`) || !strings.Contains(msgs[1], `"xhigh"`) {
		t.Fatalf("warnings = %q, want one for high and one for xhigh", msgs)
	}
}

// A 400 that does not name the parameter (a value the server rejects in prose,
// as measured: "must be low, high, xhigh, max, or an integer within [1, 100]")
// stays a provider error: no silent retry, no warning.
func TestReasoningBudget1207_UnnamedRejectionStaysAnError(t *testing.T) {
	s := &effortServer{reply: refuseEffort(`{"error":{"message":"must be low, high, xhigh, max, or an integer within [1, 100]"}}`)}
	warns := &warnRecorder{}
	c := newEffortClient(s.start(t))
	c.ReasoningEffort = "minimal"
	c.Warnf = warns.warnf
	_, err := c.Generate(context.Background(), "q")
	var pErr *model.ProviderError
	if !errors.As(err, &pErr) || pErr.Code != "OPENAI_FAILED" || pErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("err = %v, want the server's 400 as OPENAI_FAILED", err)
	}
	if n := len(s.requests()); n != 1 {
		t.Fatalf("requests = %d, want 1: a rejection that names no parameter is not retried", n)
	}
	if len(warns.all()) != 0 {
		t.Fatalf("no refusal warning for a rejection that names no parameter: %q", warns.all())
	}
}

// A completion that ran out of its cap before any answer text is OPENAI_FAILED,
// not retryable, with a message that names the cap that was sent and the two
// profile keys, and says whether the response carried reasoning. The
// reasoning text never appears.
func TestReasoningBudget1207_BudgetRanOutMessage(t *testing.T) {
	for _, tc := range []struct {
		name          string
		message       string
		wantReasoning bool
	}{
		{"empty content with reasoning", `{"content":"","reasoning":"SECRET-REASONING about the question"}`, true},
		{"null content with reasoning_content", `{"content":null,"reasoning_content":"SECRET-REASONING"}`, true},
		{"missing content with reasoning", `{"reasoning":"SECRET-REASONING"}`, true},
		{"empty content, no reasoning", `{"content":""}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &effortServer{reply: func(effortRequest) (int, string) {
				return http.StatusOK, `{"choices":[{"message":` + tc.message + `,"finish_reason":"length"}]}`
			}}
			c := openai.NewClient(s.start(t).URL+"/v1", "k")
			c.ReasoningTokens = 96
			c.ProfileName = "thinker"
			_, err := c.GenerateWithMaxTokens(context.Background(), "q", 256)
			var pErr *model.ProviderError
			if !errors.As(err, &pErr) || pErr.Code != "OPENAI_FAILED" || pErr.Retryable {
				t.Fatalf("err = %#v, want non-retryable OPENAI_FAILED", err)
			}
			if n := len(s.requests()); n != 1 {
				t.Fatalf("requests = %d, want 1: the same request runs out again, so it is not retried", n)
			}
			for _, want := range []string{"ran out before any answer text", "352", "chat_reasoning_effort", "chat_reasoning_tokens", `"thinker"`} {
				if !strings.Contains(pErr.Message, want) {
					t.Fatalf("message %q must contain %q", pErr.Message, want)
				}
			}
			if got := strings.Contains(pErr.Message, "carries reasoning"); got != tc.wantReasoning {
				t.Fatalf("message %q: mentions reasoning = %v, want %v", pErr.Message, got, tc.wantReasoning)
			}
			if strings.Contains(pErr.Message, "SECRET-REASONING") {
				t.Fatalf("the error must never carry the reasoning text: %q", pErr.Message)
			}
		})
	}
}

// An empty answer that did not run out of budget keeps the message of earlier
// versions, and a null content that did not run out stays malformed.
func TestReasoningBudget1207_OtherEmptyAnswersUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name, message, finish, want string
	}{
		{"empty, stop", `{"content":""}`, "stop", "generation response had empty content"},
		{"null, stop", `{"content":null}`, "stop", "malformed generation response: the message has no content"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &effortServer{reply: func(effortRequest) (int, string) {
				return http.StatusOK, `{"choices":[{"message":` + tc.message + `,"finish_reason":"` + tc.finish + `"}]}`
			}}
			_, err := newEffortClient(s.start(t)).Generate(context.Background(), "q")
			if err == nil || err.Error() == "" || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "chat_reasoning") {
				t.Fatalf("err = %v, want the earlier message %q", err, tc.want)
			}
		})
	}
}

// Vision keeps its rule: an empty answer is a valid answer, and a null content
// is malformed. A vision client gets none of the chat keys.
func TestReasoningBudget1207_VisionEmptyAnswerStillValid(t *testing.T) {
	s := &effortServer{reply: func(effortRequest) (int, string) {
		return http.StatusOK, `{"choices":[{"message":{"content":""},"finish_reason":"stop"}]}`
	}}
	c := newEffortClient(s.start(t))
	c.DefaultVisionModel = "vl"
	img := model.Image{MIME: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}}
	got, err := c.GenerateWithImages(context.Background(), "describe", []model.Image{img})
	if err != nil || got != "" {
		t.Fatalf("vision empty answer = %q, %v; want a valid empty answer", got, err)
	}
	s.reply = func(effortRequest) (int, string) {
		return http.StatusOK, `{"choices":[{"message":{"content":null},"finish_reason":"stop"}]}`
	}
	if _, err := c.GenerateWithImages(context.Background(), "describe", []model.Image{img}); err == nil ||
		!strings.Contains(err.Error(), "the message has no content") {
		t.Fatalf("vision null content err = %v, want malformed", err)
	}
}
