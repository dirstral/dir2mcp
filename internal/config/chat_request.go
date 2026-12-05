package config

// Chat request keys of a kind openai provider profile (SPEC §8.1.11, dir2mcp
// #1207): chat_reasoning_effort, chat_max_tokens and chat_reasoning_tokens. A
// reasoning ("thinking") model behind an OpenAI-compatible endpoint spends
// part of the completion cap on reasoning; with a short cap the answer comes
// back empty. These keys let an operator set the effort, the default budget
// and an allowance for the reasoning. With none of them set, a chat request is
// unchanged.

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/dirstral/dir2mcp/internal/provider"
	"gopkg.in/yaml.v3"
)

// reasoningEffortToken is the shape of a chat_reasoning_effort value (SPEC
// §8.1.11): 1 to 32 characters from A-Z, a-z, 0-9, _ and -. The value is passed
// through to the server, not enumerated, because servers accept different
// values; the shape check only keeps a typo or stray text off the wire.
var reasoningEffortToken = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// reasoningEffortYAML is the raw chat_reasoning_effort value: the scalar text
// and its YAML tag. It records the value as written and never fails to decode,
// so validation can accept a string or an integer and report every other value
// as CONFIG_INVALID with the profile and the key, instead of a yaml decode
// error that names neither. A YAML null leaves the pointer field nil, which is
// the same as an absent key.
type reasoningEffortYAML struct {
	tag   string
	value string
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (e *reasoningEffortYAML) UnmarshalYAML(n *yaml.Node) error {
	e.tag = n.ShortTag()
	e.value = ""
	if n.Kind != yaml.ScalarNode {
		return nil
	}
	e.value = n.Value
	if e.tag == "!!int" {
		// SPEC §8.1.11: a YAML integer is accepted as its decimal string, so
		// 50 and "50" are the same value (and 0x32 is "50" too).
		var i int64
		if err := n.Decode(&i); err == nil {
			e.value = strconv.FormatInt(i, 10)
		}
	}
	return nil
}

// token returns the value to send, or "" when the key is absent or the value
// is not a string or an integer. It does not check the shape: validation does,
// at load, before any request is built.
func (e *reasoningEffortYAML) token() string {
	if e == nil || (e.tag != "!!str" && e.tag != "!!int") {
		return ""
	}
	return e.value
}

// problem returns why the value is not a valid effort, or "" when it is valid.
func (e *reasoningEffortYAML) problem() string {
	switch {
	case e.tag != "!!str" && e.tag != "!!int":
		return fmt.Sprintf("must be a string or an integer, not a YAML %s value", strings.TrimPrefix(e.tag, "!!"))
	case strings.TrimSpace(e.value) == "":
		return "is set but empty; set a value that the server accepts (for example none or low) or remove the key"
	case !reasoningEffortToken.MatchString(e.value):
		return fmt.Sprintf("%q is not a token of 1 to 32 characters from A-Z, a-z, 0-9, _ and -", e.value)
	}
	return ""
}

// intOrZero dereferences an optional integer key; absent is 0.
func intOrZero(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

// mergeChatRequestKeys overlays the chat request keys of a user profile onto
// the built-in profile of the same name, per key: a key the user declares wins,
// an absent key keeps the built-in value (no built-in profile sets one today).
func mergeChatRequestKeys(base *providerProfileYAML, up providerProfileYAML) {
	if up.ChatReasoningEffort != nil {
		base.ChatReasoningEffort = up.ChatReasoningEffort
	}
	if up.ChatMaxTokens != nil {
		base.ChatMaxTokens = up.ChatMaxTokens
	}
	if up.ChatReasoningTokens != nil {
		base.ChatReasoningTokens = up.ChatReasoningTokens
	}
}

// hasChatRequestKeys reports whether a profile declares any chat request key.
func hasChatRequestKeys(p providerProfileYAML) bool {
	return p.ChatReasoningEffort != nil || p.ChatMaxTokens != nil || p.ChatReasoningTokens != nil
}

// validateChatRequestKeys enforces the static rules of SPEC §8.1.11 on every
// profile that declares a chat request key. Each failure is CONFIG_INVALID and
// names the profile and the key:
//
//   - a key on a profile whose kind is not openai (no other adapter reads
//     them, so the key would be inert);
//   - a chat_reasoning_effort that is empty, is not a token, or is a YAML
//     value other than a string or an integer;
//   - a chat_max_tokens less than 1;
//   - a chat_reasoning_tokens less than 0.
//
// Profiles are checked in sorted name order so the reported error is stable.
// The merged kind is used, so a user profile that overrides a built-in without
// restating its kind is checked against the built-in's kind.
func (c *Config) validateChatRequestKeys() error {
	declared := c.providersDoc.Providers
	if len(declared) == 0 {
		return nil
	}
	names := make([]string, 0, len(declared))
	for name, p := range declared {
		if hasChatRequestKeys(p) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	byName := c.Providers().ByName()
	for _, name := range names {
		if err := validateChatRequestProfile(name, byName[name].Kind, declared[name]); err != nil {
			return err
		}
	}
	return nil
}

// validateChatRequestProfile checks the chat request keys of one profile.
func validateChatRequestProfile(name string, kind provider.Kind, p providerProfileYAML) error {
	if kind != provider.KindOpenAI {
		return fmt.Errorf(
			"CONFIG_INVALID: provider profile %q declares %s, but its kind is %q; the chat request keys apply to kind openai only (SPEC §8.1.11)",
			name, firstChatRequestKey(p), kind)
	}
	if p.ChatReasoningEffort != nil {
		if why := p.ChatReasoningEffort.problem(); why != "" {
			return fmt.Errorf("CONFIG_INVALID: provider profile %q: chat_reasoning_effort %s (SPEC §8.1.11)", name, why)
		}
	}
	if p.ChatMaxTokens != nil && *p.ChatMaxTokens < 1 {
		return fmt.Errorf(
			"CONFIG_INVALID: provider profile %q: chat_max_tokens must be at least 1, got %d; remove the key for the default of 4096 (SPEC §8.1.11)",
			name, *p.ChatMaxTokens)
	}
	if p.ChatReasoningTokens != nil && *p.ChatReasoningTokens < 0 {
		return fmt.Errorf(
			"CONFIG_INVALID: provider profile %q: chat_reasoning_tokens must not be negative, got %d (SPEC §8.1.11)",
			name, *p.ChatReasoningTokens)
	}
	return nil
}

// firstChatRequestKey names the first chat request key a profile declares, for
// the wrong-kind message.
func firstChatRequestKey(p providerProfileYAML) string {
	switch {
	case p.ChatReasoningEffort != nil:
		return "chat_reasoning_effort"
	case p.ChatMaxTokens != nil:
		return "chat_max_tokens"
	default:
		return "chat_reasoning_tokens"
	}
}
