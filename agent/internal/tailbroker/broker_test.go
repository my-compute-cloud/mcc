package tailbroker

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const token = "0123456789abcdef0123456789abcdef-token"

// fakeHeadscale records what it is asked and answers as headscale 0.28+ does.
type fakeHeadscale struct {
	mu     sync.Mutex
	bodies []map[string]any
	status int
}

func (f *fakeHeadscale) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer hs-api-key" {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if f.status != 0 {
		http.Error(w, "boom", f.status)
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/preauthkey":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.mu.Unlock()
		_, _ = io.WriteString(w, `{"preAuthKey":{"id":"7","key":"hskey-auth-abc-secret","aclTags":["tag:mcc-host"]}}`)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/preauthkey":
		_, _ = io.WriteString(w, `{"preAuthKeys":[]}`)
	default:
		http.NotFound(w, r)
	}
}

func setup(t *testing.T, mut func(*Config)) (*fakeHeadscale, *httptest.Server) {
	t.Helper()
	hs := &fakeHeadscale{}
	hsSrv := httptest.NewServer(hs)
	t.Cleanup(hsSrv.Close)
	c := Config{
		HeadscaleURL: hsSrv.URL + "/",
		APIKey:       "hs-api-key",
		Token:        token,
		Now:          func() time.Time { return time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC) },
	}
	if mut != nil {
		mut(&c)
	}
	b, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	return hs, srv
}

func call(t *testing.T, srv *httptest.Server, method, path, auth, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func TestMakesASingleUseTaggedKey(t *testing.T) {
	hs, srv := setup(t, nil)
	status, out := call(t, srv, "POST", "/v1/keys", "Bearer "+token, `{"tag":"tag:mcc-host"}`)
	if status != http.StatusCreated {
		t.Fatalf("status %d: %v", status, out)
	}
	if out["key"] != "hskey-auth-abc-secret" || out["tag"] != "tag:mcc-host" || out["ephemeral"] != false {
		t.Fatalf("answer %v", out)
	}
	if out["expiration"] != "2026-12-15T10:10:00Z" {
		t.Fatalf("expiration %v", out["expiration"])
	}
	got := hs.bodies[0]
	if got["reusable"] != false || got["ephemeral"] != false || got["expiration"] != "2026-12-15T10:10:00Z" {
		t.Fatalf("asked headscale for %v", got)
	}
	if _, hasUser := got["user"]; hasUser {
		t.Fatalf("a tagged key must have no user: %v", got)
	}
	if tags := got["aclTags"].([]any); len(tags) != 1 || tags[0] != "tag:mcc-host" {
		t.Fatalf("tags %v", got["aclTags"])
	}
}

func TestTheTagDecidesEphemeral(t *testing.T) {
	hs, srv := setup(t, nil)
	// A caller cannot ask for a non-ephemeral job key: there is nothing in the request to ask with.
	status, out := call(t, srv, "POST", "/v1/keys", "Bearer "+token, `{"tag":"tag:mcc-job","ephemeral":false,"reusable":true}`)
	if status != http.StatusCreated || out["ephemeral"] != true {
		t.Fatalf("status %d: %v", status, out)
	}
	if hs.bodies[0]["ephemeral"] != true || hs.bodies[0]["reusable"] != false {
		t.Fatalf("asked headscale for %v", hs.bodies[0])
	}
}

func TestRefusesWhatItIsNotFor(t *testing.T) {
	hs, srv := setup(t, nil)
	cases := []struct {
		name, method, path, auth, body string
		want                           int
	}{
		{"no token", "POST", "/v1/keys", "", `{"tag":"tag:mcc-host"}`, 401},
		{"wrong token", "POST", "/v1/keys", "Bearer " + token + "x", `{"tag":"tag:mcc-host"}`, 401},
		{"API key as token", "POST", "/v1/keys", "Bearer hs-api-key", `{"tag":"tag:mcc-host"}`, 401},
		{"another tag", "POST", "/v1/keys", "Bearer " + token, `{"tag":"tag:admin"}`, 403},
		{"no tag", "POST", "/v1/keys", "Bearer " + token, `{}`, 403},
		{"not JSON", "POST", "/v1/keys", "Bearer " + token, `tag`, 400},
		{"headscale passthrough", "GET", "/api/v1/node", "Bearer " + token, ``, 404},
	}
	for _, c := range cases {
		if status, out := call(t, srv, c.method, c.path, c.auth, c.body); status != c.want {
			t.Errorf("%s: status %d, want %d (%v)", c.name, status, c.want, out)
		}
	}
	if len(hs.bodies) != 0 {
		t.Fatalf("headscale was asked for %d keys", len(hs.bodies))
	}
}

func TestLimitsKeysPerMinute(t *testing.T) {
	_, srv := setup(t, func(c *Config) { c.PerMinute = 2 })
	for i, want := range []int{201, 201, 429} {
		if status, _ := call(t, srv, "POST", "/v1/keys", "Bearer "+token, `{"tag":"tag:mcc-host"}`); status != want {
			t.Fatalf("key %d: status %d, want %d", i, status, want)
		}
	}
}

func TestHealth(t *testing.T) {
	hs, srv := setup(t, nil)
	status, out := call(t, srv, "GET", "/v1/health", "Bearer "+token, "")
	if status != 200 || out["ok"] != true {
		t.Fatalf("status %d: %v", status, out)
	}
	hs.status = http.StatusUnauthorized
	status, out = call(t, srv, "GET", "/v1/health", "Bearer "+token, "")
	if status != http.StatusBadGateway || out["ok"] != false || !strings.Contains(out["error"].(string), "401") {
		t.Fatalf("status %d: %v", status, out)
	}
}

func TestConfigChecks(t *testing.T) {
	base := Config{HeadscaleURL: "http://x", APIKey: "k", Token: token}
	if _, err := New(base); err != nil {
		t.Fatal(err)
	}
	short := base
	short.Token = "short"
	if _, err := New(short); err == nil {
		t.Fatal("a short token was accepted")
	}
	bad := base
	bad.Tags = []Tag{{Name: "mcc-host"}}
	if _, err := New(bad); err == nil {
		t.Fatal("a tag without tag: was accepted")
	}
}
