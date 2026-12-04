package config

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dirstral/dir2mcp/internal/provider"
)

// writeSynopsisKeys writes the media.synopsis keys of the config snapshot
// (SPEC §8.13.1). An unset prompt is written as no key at all: an empty value
// would read back as a set, empty prompt, which is CONFIG_INVALID.
func writeSynopsisKeys(cfg persistedConfig, writeScalar func(key, value string), writeBool func(key string, value bool), writeInt func(key string, value int)) {
	writeBool("media_synopsis_enabled", cfg.SynopsisEnabled)
	if cfg.SynopsisPrompt != nil {
		writeScalar("media_synopsis_prompt", *cfg.SynopsisPrompt)
	}
	if cfg.SynopsisFinalPrompt != nil {
		writeScalar("media_synopsis_final_prompt", *cfg.SynopsisFinalPrompt)
	}
	writeInt("media_synopsis_max_input_chars", cfg.SynopsisMaxInputChars)
	writeInt("media_synopsis_max_output_tokens", cfg.SynopsisMaxOutputTokens)
	writeBool("media_synopsis_include_captions", cfg.SynopsisIncludeCaptions)
}

// validateSynopsis applies the CONFIG_INVALID rules of SPEC §8.13.1. The
// prompt and limit rules apply also while the step is off. The binding rules
// for a set model.synopsis.provider are static, so they apply also while the
// step is off. The rule for an unset provider applies only when the step is
// on: then the chat binding must resolve to a profile. A binding that is
// valid but has no credential is not an error here: the synopsis pass logs
// one warning and writes no synopsis in the run.
func (c *Config) validateSynopsis() error {
	if c.SynopsisPrompt != nil && strings.TrimSpace(*c.SynopsisPrompt) == "" {
		return fmt.Errorf("CONFIG_INVALID: media.synopsis.prompt is set but empty; remove the key to use the default prompt")
	}
	if c.SynopsisFinalPrompt != nil && strings.TrimSpace(*c.SynopsisFinalPrompt) == "" {
		return fmt.Errorf("CONFIG_INVALID: media.synopsis.final_prompt is set but empty; remove the key to use the default final prompt")
	}
	if c.SynopsisMaxInputChars < MinSynopsisMaxInputChars {
		return fmt.Errorf("CONFIG_INVALID: media.synopsis.max_input_chars must be at least %d, got %d", MinSynopsisMaxInputChars, c.SynopsisMaxInputChars)
	}
	if c.SynopsisMaxOutputTokens < MinSynopsisMaxOutputTokens {
		return fmt.Errorf("CONFIG_INVALID: media.synopsis.max_output_tokens must be at least %d, got %d", MinSynopsisMaxOutputTokens, c.SynopsisMaxOutputTokens)
	}
	r := c.Providers()
	// With model.synopsis.provider unset, the binding is the chat binding.
	// While the step is off, that binding is not checked here: a chat binding
	// that does not resolve is not a synopsis error. A set provider gets the
	// static check also while the step is off.
	if !c.SynopsisEnabled && !r.synopsisProviderSet() {
		return nil
	}
	_, ok, err := r.ResolveSynopsis()
	if err != nil {
		return err
	}
	if ok || !c.SynopsisEnabled {
		return nil
	}
	if r.SynopsisNoChatProvider() {
		return fmt.Errorf("CONFIG_INVALID: media.synopsis.enabled needs a chat provider; set model.synopsis.provider or model.chat.provider, or give a chat profile its credential")
	}
	return nil
}

// synopsisBinding names the synopsis binding in a CONFIG_INVALID message:
// "model.synopsis.provider".
const synopsisBinding provider.Capability = "model.synopsis"

// ResolveSynopsis resolves the synopsis binding (SPEC §8.13.1). It uses the
// chat cell of the capability matrix.
//
// When model.synopsis.provider is unset, the binding is the chat binding: its
// provider and its model, as `ask` uses them. When it is set, the binding is
// that profile with model.synopsis.model, else the profile's chat_model.
//
// ok is false when the binding resolves to no usable profile: the profile has
// no credential, or no chat profile resolves at all. err is a
// *provider.ConfigError for a binding that can never work: a profile that does
// not exist, a kind that cannot serve chat, or a set provider with no known
// model.
func (r ProviderResolution) ResolveSynopsis() (p provider.Profile, ok bool, err error) {
	name := strings.TrimSpace(r.doc.Model.Synopsis.Provider)
	if name == "" {
		p, err = r.Resolve(provider.CapChat)
	} else {
		p, err = provider.Select(r.precedence, r.byName, provider.CapChat, name, false)
		switch {
		case errors.Is(err, provider.ErrNoProvider):
			// The profile has no credential. The model rule is static, so
			// it applies also to a binding that is off.
			if _, modelErr := r.synopsisModel(r.byName[name]); modelErr != nil {
				return provider.Profile{}, false, modelErr
			}
		case err == nil:
			p, err = r.synopsisModel(p)
		default:
			// An error names the synopsis binding, not the chat binding.
			var ce *provider.ConfigError
			if errors.As(err, &ce) {
				ce.Capability = synopsisBinding
			}
		}
	}
	if errors.Is(err, provider.ErrNoProvider) {
		return provider.Profile{}, false, nil
	}
	if err != nil {
		return provider.Profile{}, false, err
	}
	return p, true, nil
}

// synopsisModel applies model.synopsis.model to the profile of a set
// model.synopsis.provider. A binding with no known model is CONFIG_INVALID
// (SPEC §8.13.1).
func (r ProviderResolution) synopsisModel(p provider.Profile) (provider.Profile, error) {
	if m := strings.TrimSpace(r.doc.Model.Synopsis.Model); m != "" {
		p.ChatModel = m
	}
	if strings.TrimSpace(p.ChatModel) == "" {
		return provider.Profile{}, &provider.ConfigError{Capability: synopsisBinding, Profile: p.Name,
			Reason: "no synopsis model is known: set model.synopsis.model or the profile's chat_model"}
	}
	return p, nil
}

// synopsisProviderSet reports whether model.synopsis.provider is set.
func (r ProviderResolution) synopsisProviderSet() bool {
	return strings.TrimSpace(r.doc.Model.Synopsis.Provider) != ""
}

// SynopsisNoChatProvider reports whether the synopsis binding has no profile
// at all: model.synopsis.provider and model.chat.provider are unset and no
// profile is eligible for chat (SPEC §8.13.1). A named profile with no
// credential is a binding that is valid but off, so it does not count.
func (r ProviderResolution) SynopsisNoChatProvider() bool {
	if strings.TrimSpace(r.doc.Model.Synopsis.Provider) != "" || strings.TrimSpace(r.explicit(provider.CapChat)) != "" {
		return false
	}
	_, err := r.Resolve(provider.CapChat)
	return errors.Is(err, provider.ErrNoProvider)
}
