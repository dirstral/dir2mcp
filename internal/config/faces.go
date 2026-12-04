package config

import (
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
)

// Face detection defaults and bounds (SPEC §8.14.1). Face detection is off by
// default.
const (
	DefaultFacesEngine                = "off"
	DefaultFacesImageHeight           = 720
	DefaultFacesMinScore              = 0.6
	DefaultFacesMinFacePX             = 24
	DefaultFacesMaxFacesPerFrame      = 32
	DefaultFacesTimeout               = 10 * time.Minute
	DefaultFacesTimeoutPerMediaSecond = 1.0
	// MinFacesImageHeight, MinFacesMinFacePX and MinFacesMaxFacesPerFrame
	// bound the keys.
	MinFacesImageHeight      = 64
	MinFacesMinFacePX        = 8
	MinFacesMaxFacesPerFrame = 1
)

// applyFacesFileParsed copies the set media.faces file fields (SPEC §8.14.1)
// onto cfg.
func applyFacesFileParsed(cfg *Config, fc fileConfig) {
	setIfPresent(&cfg.FacesEngine, fc.FacesEngine)
	setIfPresent(&cfg.FacesBaseURL, fc.FacesBaseURL)
	setIfPresent(&cfg.FacesImageHeight, fc.FacesImageHeight)
	setIfPresent(&cfg.FacesMinScore, fc.FacesMinScore)
	setIfPresent(&cfg.FacesMinFacePX, fc.FacesMinFacePX)
	setIfPresent(&cfg.FacesMaxFacesPerFrame, fc.FacesMaxFacesPerFrame)
	setIfPresent(&cfg.FacesTimeout, fc.FacesTimeout)
	setIfPresent(&cfg.FacesTimeoutPerMediaSecond, fc.FacesTimeoutPerMediaSecond)
}

// validateFaces applies the engine rules of SPEC §8.14.1: the engine is off
// or serve, and serve needs shots and an absolute http(s) base_url with a
// host and no user information. No error repeats the URL.
func (c *Config) validateFaces() error {
	switch strings.ToLower(strings.TrimSpace(c.FacesEngine)) {
	case "", "off":
		return nil
	case "serve":
	default:
		return fmt.Errorf("CONFIG_INVALID: media.faces.engine %q is not a face detection engine; use off or serve", c.FacesEngine)
	}
	if detector := strings.ToLower(strings.TrimSpace(c.ShotsDetector)); detector == "" || detector == "off" {
		return fmt.Errorf("CONFIG_INVALID: media.faces.engine serve needs shots; set media.shots.detector to ffmpeg or serve")
	}
	u, err := url.Parse(strings.TrimSpace(c.FacesBaseURL))
	if err != nil || u.Opaque != "" || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("CONFIG_INVALID: media.faces.engine \"serve\" requires media.faces.base_url to be an absolute http(s) URL with a host")
	}
	if u.User != nil {
		return fmt.Errorf("CONFIG_INVALID: media.faces.base_url must not embed credentials (user:password@host)")
	}
	return nil
}

// validateFacesNumbers applies the number rules of SPEC §8.14.1. They hold
// also while the engine is off.
func (c *Config) validateFacesNumbers() error {
	finite := func(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
	if c.FacesImageHeight < MinFacesImageHeight {
		return fmt.Errorf("CONFIG_INVALID: media.faces.image_height must be at least %d, got %d", MinFacesImageHeight, c.FacesImageHeight)
	}
	if !finite(c.FacesMinScore) || c.FacesMinScore < 0 || c.FacesMinScore > 1 {
		return fmt.Errorf("CONFIG_INVALID: media.faces.min_score must be a finite number in [0, 1], got %v", c.FacesMinScore)
	}
	if c.FacesMinFacePX < MinFacesMinFacePX {
		return fmt.Errorf("CONFIG_INVALID: media.faces.min_face_px must be at least %d, got %d", MinFacesMinFacePX, c.FacesMinFacePX)
	}
	if c.FacesMaxFacesPerFrame < MinFacesMaxFacesPerFrame {
		return fmt.Errorf("CONFIG_INVALID: media.faces.max_faces_per_frame must be at least %d, got %d", MinFacesMaxFacesPerFrame, c.FacesMaxFacesPerFrame)
	}
	// An infinite timeout_per_media_second is refused like NaN: the file
	// loader rejects both, so a saved config must never hold one.
	if c.FacesTimeout < 0 || !finite(c.FacesTimeoutPerMediaSecond) || c.FacesTimeoutPerMediaSecond < 0 {
		return fmt.Errorf("CONFIG_INVALID: media.faces.timeout and media.faces.timeout_per_media_second must be non-negative and finite")
	}
	return nil
}
