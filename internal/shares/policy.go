// Package shares defines the search-only grants of a publisher. Policies are
// operator-managed snapshots. A reader must load the current snapshot before
// releasing results, even on an already authenticated connection.
package shares

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type Policy struct {
	Publisher string  `json:"publisher"`
	Shares    []Share `json:"shares"`
}

type Share struct {
	ID         string           `json:"id"`
	Revision   string           `json:"revision"`
	PathPrefix string           `json:"path_prefix"`
	Assets     map[string]Asset `json:"assets"`
	Consumers  []Consumer       `json:"consumers"`
}

type Asset struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Owner   string `json:"owner"`
	License string `json:"license"`
}

type Consumer struct {
	ID           string    `json:"id"`
	TokenEnv     string    `json:"token_env"`
	Scopes       []string  `json:"scopes"`
	ExpiresAt    time.Time `json:"expires_at"`
	PerMinute    int64     `json:"per_minute"`
	Monthly      int64     `json:"monthly"`
	MonthlyChars int64     `json:"monthly_chars"`
	tokenDigest  [sha256.Size]byte
}

var (
	slug           = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	envKey         = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
	errInvalid     = errors.New("shares: invalid policy")
	errCredentials = errors.New("shares: invalid or reused credentials")
)

// Load validates the entire file each time. Errors never echo operator data,
// path names, JSON keys, or credentials. Replace the file by atomic rename.
func Load(path string) (*Policy, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("shares: cannot open policy")
	}
	defer func() { _ = file.Close() }()
	const maxBytes = 16 << 20
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil || len(data) > maxBytes || !utf8.Valid(data) {
		return nil, errInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var p Policy
	if dec.Decode(&p) != nil || dec.Decode(new(any)) != io.EOF || !uniqueKeys(json.NewDecoder(bytes.NewReader(data)), false) {
		return nil, errInvalid
	}
	if err := p.validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

// encoding/json otherwise accepts duplicate keys and case-insensitive field
// names. Merging duplicate asset maps could inadvertently retain revoked paths.
// Only the asset map has arbitrary keys (case-sensitive relative paths).
func uniqueKeys(dec *json.Decoder, assetMap bool) bool {
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	delim, composite := tok.(json.Delim)
	if !composite {
		return true
	}
	seen := make(map[string]bool)
	for dec.More() {
		var key string
		if delim == '{' {
			t, err := dec.Token()
			key, _ = t.(string)
			if err != nil || seen[key] || (!assetMap && key != strings.ToLower(key)) {
				return false
			}
			seen[key] = true
		}
		if !uniqueKeys(dec, !assetMap && key == "assets") {
			return false
		}
	}
	_, err = dec.Token()
	return err == nil
}

func (p *Policy) validate() error {
	if !slug.MatchString(p.Publisher) || p.Shares == nil {
		return errInvalid
	}
	shares := make(map[string]bool)
	tokens := make(map[[sha256.Size]byte]bool)
	admin := strings.TrimSpace(os.Getenv("DIR2MCP_AUTH_TOKEN"))
	tokens[sha256.Sum256([]byte(admin))] = true
	for i := range p.Shares {
		s := &p.Shares[i]
		if !slug.MatchString(s.ID) || shares[s.ID] || !slug.MatchString(s.Revision) || !s.validAssets() || s.Consumers == nil {
			return errInvalid
		}
		shares[s.ID] = true
		if err := s.resolveConsumers(tokens); err != nil {
			return err
		}
	}
	return nil
}

func validPath(path string) bool {
	if !fs.ValidPath(path) || len(path) > 4096 || strings.ContainsAny(path, "\\:") || strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		if strings.HasPrefix(part, ".") || strings.TrimSpace(part) != part {
			return false
		}
	}
	return true
}

func validLabel(v string) bool {
	return strings.TrimSpace(v) != "" && utf8.RuneCountInString(v) <= 512 && strings.IndexFunc(v, unicode.IsControl) < 0
}

func (s *Share) validAssets() bool {
	dir, ok := strings.CutSuffix(s.PathPrefix, "/")
	if !ok || len(s.PathPrefix) > 4096 || !validPath(dir) || s.Assets == nil {
		return false
	}
	ids := make(map[string]bool)
	for path, a := range s.Assets {
		if !strings.HasPrefix(path, s.PathPrefix) || !validPath(path) || ids[a.ID] || !slug.MatchString(a.ID) {
			return false
		}
		if !validLabel(a.Title) || !validLabel(a.Owner) || !validLabel(a.License) {
			return false
		}
		ids[a.ID] = true
	}
	return true
}

func (s *Share) resolveConsumers(tokens map[[sha256.Size]byte]bool) error {
	ids := make(map[string]bool)
	for i := range s.Consumers {
		c := &s.Consumers[i]
		if !slug.MatchString(c.ID) || ids[c.ID] || !envKey.MatchString(c.TokenEnv) || !c.validGrant() {
			return errInvalid
		}
		ids[c.ID] = true
		token := os.Getenv(c.TokenEnv)
		if len(token) < 16 || strings.IndexFunc(token, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
			return errCredentials
		}
		c.tokenDigest = sha256.Sum256([]byte(token))
		if tokens[c.tokenDigest] {
			return errCredentials
		}
		tokens[c.tokenDigest] = true
	}
	return nil
}

func (c *Consumer) validGrant() bool {
	return len(c.Scopes) == 1 && c.Scopes[0] == "search" && !c.ExpiresAt.IsZero() &&
		c.PerMinute > 0 && c.Monthly > 0 && c.MonthlyChars > 0
}

// UsesToken lets the server reject overlap with its file-based administrator
// credential. Load already rejects overlap with DIR2MCP_AUTH_TOKEN.
func (p *Policy) UsesToken(raw string) bool {
	sum := sha256.Sum256([]byte(raw))
	for _, s := range p.Shares {
		for _, c := range s.Consumers {
			if subtle.ConstantTimeCompare(sum[:], c.tokenDigest[:]) == 1 {
				return true
			}
		}
	}
	return false
}

// Authorize takes the raw bearer value and only returns an unexpired search
// grant for the requested share. Never fall through to the main server token.
func (p *Policy) Authorize(shareID, bearer string, now time.Time) (*Share, *Consumer, bool) {
	sum := sha256.Sum256([]byte(bearer))
	for i := range p.Shares {
		s := &p.Shares[i]
		if s.ID != shareID {
			continue
		}
		for j := range s.Consumers {
			c := &s.Consumers[j]
			if subtle.ConstantTimeCompare(sum[:], c.tokenDigest[:]) == 1 && c.validGrant() && now.Before(c.ExpiresAt) {
				return s, c, true
			}
		}
	}
	return nil, nil, false
}
