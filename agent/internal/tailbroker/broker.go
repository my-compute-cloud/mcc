// Package tailbroker is the one thing MCC's control plane may ask of a cloud's headscale: a
// pre-auth key for a node to join with (docs/tailnet.md, section 2).
//
// It runs next to headscale and holds headscale's API key, which can do anything to the
// tailnet. The control plane holds only the broker's bearer token, and the broker answers it
// with keys that are tagged with a tag of the broker's own list, single-use, short-lived, and
// ephemeral or not as that tag says. Nothing the caller sends widens that.
package tailbroker

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// KeyTTL is how long a key the broker makes stays usable. A host uses its key at once.
const KeyTTL = 10 * time.Minute

// Tag is a tag the broker makes keys for, and whether nodes that join with it are ephemeral:
// removed by headscale soon after they go offline.
type Tag struct {
	Name      string
	Ephemeral bool
}

// DefaultTags are the tags the broker makes keys for unless told otherwise: hosts, which stay,
// and job VMs, which go with the VM.
var DefaultTags = []Tag{{Name: "tag:mcc-host"}, {Name: "tag:mcc-job", Ephemeral: true}}

// Config is what the broker needs to run.
type Config struct {
	// HeadscaleURL is where headscale's API answers, normally http://127.0.0.1:8080.
	HeadscaleURL string
	// APIKey is headscale's API key. It never leaves the broker.
	APIKey string
	// Token is what the control plane presents as "Authorization: Bearer <token>".
	Token string
	Tags  []Tag
	// PerMinute caps the keys made in any minute; 0 means 30.
	PerMinute int
	Client    *http.Client
	Now       func() time.Time
	Log       *slog.Logger
}

// Broker answers the control plane.
type Broker struct {
	c    Config
	mu   sync.Mutex
	made []time.Time // when each key of the last minute was made
}

// New checks the configuration and returns a broker.
func New(c Config) (*Broker, error) {
	if c.HeadscaleURL == "" {
		return nil, errors.New("the headscale URL is not set")
	}
	if c.APIKey == "" {
		return nil, errors.New("headscale's API key is not set")
	}
	if len(c.Token) < 32 {
		return nil, errors.New("the broker token must be at least 32 characters")
	}
	if len(c.Tags) == 0 {
		c.Tags = DefaultTags
	}
	for _, t := range c.Tags {
		if !strings.HasPrefix(t.Name, "tag:") || len(t.Name) < 5 {
			return nil, fmt.Errorf("%q is not a tag: tags start with tag:", t.Name)
		}
	}
	if c.PerMinute <= 0 {
		c.PerMinute = 30
	}
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 15 * time.Second}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	c.HeadscaleURL = strings.TrimRight(c.HeadscaleURL, "/")
	return &Broker{c: c}, nil
}

// ServeHTTP answers POST /v1/keys and GET /v1/health. Both need the token.
func (b *Broker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !b.authorized(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, "missing or wrong token")
		return
	}
	switch {
	case r.URL.Path == "/v1/keys" && r.Method == http.MethodPost:
		b.createKey(w, r)
	case r.URL.Path == "/v1/health" && r.Method == http.MethodGet:
		b.health(w, r)
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func (b *Broker) authorized(r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(got), []byte(b.c.Token)) == 1
}

// KeyRequest is the body of POST /v1/keys.
type KeyRequest struct {
	Tag string `json:"tag"`
}

// KeyResponse is its answer.
type KeyResponse struct {
	Key        string    `json:"key"`
	Tag        string    `json:"tag"`
	Ephemeral  bool      `json:"ephemeral"`
	Expiration time.Time `json:"expiration"`
}

func (b *Broker) createKey(w http.ResponseWriter, r *http.Request) {
	var req KeyRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "the body must be JSON: {\"tag\": \"tag:…\"}")
		return
	}
	tag, ok := b.tag(req.Tag)
	if !ok {
		writeError(w, http.StatusForbidden, fmt.Sprintf("this broker makes no keys for %q", req.Tag))
		return
	}
	if !b.allow() {
		writeError(w, http.StatusTooManyRequests, "too many keys this minute")
		return
	}
	expiration := b.c.Now().Add(KeyTTL).UTC()
	// No user: since headscale 0.28 a key with tags and no user makes a node owned by its tags.
	body, _ := json.Marshal(map[string]any{
		"reusable":   false,
		"ephemeral":  tag.Ephemeral,
		"expiration": expiration.Format(time.RFC3339),
		"aclTags":    []string{tag.Name},
	})
	var out struct {
		PreAuthKey struct {
			Key string `json:"key"`
		} `json:"preAuthKey"`
	}
	if err := b.headscale(r.Context(), http.MethodPost, "/api/v1/preauthkey", body, &out); err != nil {
		b.c.Log.Error("headscale refused a key", "tag", tag.Name, "err", err)
		writeError(w, http.StatusBadGateway, "headscale did not make the key: "+err.Error())
		return
	}
	if out.PreAuthKey.Key == "" {
		writeError(w, http.StatusBadGateway, "headscale answered without a key")
		return
	}
	b.c.Log.Info("made a key", "tag", tag.Name, "ephemeral", tag.Ephemeral, "expiration", expiration)
	writeJSON(w, http.StatusCreated, KeyResponse{Key: out.PreAuthKey.Key, Tag: tag.Name, Ephemeral: tag.Ephemeral, Expiration: expiration})
}

// HealthResponse is the answer to GET /v1/health.
type HealthResponse struct {
	OK   bool     `json:"ok"`
	Tags []string `json:"tags"`
	// Error says what is wrong when OK is false.
	Error string `json:"error,omitempty"`
}

// health checks that headscale answers and accepts the API key, which listing keys needs.
func (b *Broker) health(w http.ResponseWriter, r *http.Request) {
	tags := make([]string, len(b.c.Tags))
	for i, t := range b.c.Tags {
		tags[i] = t.Name
	}
	if err := b.headscale(r.Context(), http.MethodGet, "/api/v1/preauthkey", nil, nil); err != nil {
		writeJSON(w, http.StatusBadGateway, HealthResponse{Tags: tags, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, HealthResponse{OK: true, Tags: tags})
}

func (b *Broker) tag(name string) (Tag, bool) {
	for _, t := range b.c.Tags {
		if t.Name == name {
			return t, true
		}
	}
	return Tag{}, false
}

// allow counts a key against the minute's limit, or says the limit is reached.
func (b *Broker) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.c.Now()
	kept := b.made[:0]
	for _, t := range b.made {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	b.made = kept
	if len(b.made) >= b.c.PerMinute {
		return false
	}
	b.made = append(b.made, now)
	return true
}

func (b *Broker) headscale(ctx context.Context, method, path string, body []byte, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.c.HeadscaleURL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+b.c.APIKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := b.c.Client.Do(req)
	if err != nil {
		return fmt.Errorf("headscale did not answer: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("headscale answered %d: %s", res.StatusCode, strings.TrimSpace(string(raw[:min(len(raw), 300)])))
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("headscale's answer was not JSON: %w", err)
		}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
