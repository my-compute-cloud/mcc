package provider

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// defaultServer is the control plane used when the configuration, the environment and a
// saved sign-in name no other. The command line's is the same (agent/internal/api).
const defaultServer = "https://api.mycompute.cloud"

// client calls the control plane's API, as the command line does (agent/internal/api). It is
// kept apart from the agent's module so that the agent does not depend on Terraform's.
type client struct {
	server string
	token  string
	http   *http.Client
}

func newClient(server, token string) *client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	// The control plane is reached with post-quantum TLS only, as the agent and the command line
	// reach it (agent/internal/pqtls).
	t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}}
	return &client{server: strings.TrimSuffix(server, "/"), token: token, http: &http.Client{Transport: t, Timeout: 60 * time.Second}}
}

// apiError is an answer from the API that is not a success.
type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string {
	if e.message == "" {
		return fmt.Sprintf("the control plane answered %d", e.status)
	}
	return fmt.Sprintf("%s (%d)", e.message, e.status)
}

func isNotFound(err error) bool {
	var e *apiError
	return errors.As(err, &e) && e.status == http.StatusNotFound
}

// do sends in as JSON, if it is not nil, and decodes the answer into out, if it is not nil.
func (c *client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.server+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("reaching %s: %w", c.server, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if res.StatusCode == http.StatusUnauthorized && e.Error == "unauthorized" {
			e.Error = "the token was refused: give the provider a current API token, or run `mcc auth login`"
		}
		return &apiError{status: res.StatusCode, message: e.Error}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("the control plane's answer could not be read: %w", err)
		}
	}
	return nil
}

// seg escapes one segment of a path: a name may hold characters a path cannot.
func seg(s string) string { return url.PathEscape(s) }

// savedSignIn is what `mcc auth login` leaves on this machine (agent/internal/api/credentials.go).
type savedSignIn struct {
	Server string `json:"server"`
	Token  string `json:"token"`
}

func loadSavedSignIn() (savedSignIn, bool) {
	var s savedSignIn
	p := os.Getenv("MCC_CREDENTIALS")
	if p == "" {
		if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
			p = filepath.Join(x, "mcc", "credentials.json")
		} else if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, ".config", "mcc", "credentials.json")
		}
	}
	if p == "" {
		return s, false
	}
	b, err := os.ReadFile(p)
	if err != nil || json.Unmarshal(b, &s) != nil || s.Token == "" || s.Server == "" {
		return s, false
	}
	return s, true
}

// The API's answers, as much of them as the provider uses.

type imageJSON struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Source      string            `json:"source"`
	Platform    string            `json:"platform"`
	HostSources map[string]string `json:"host_sources"`
	WarmVMs     int64             `json:"warm_vms"`
}

// poolJSON is GET /api/v1/pools/:id: the pool as status shows it.
type poolJSON struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Label             string `json:"label"`
	Isolation         string `json:"isolation"`
	SpillAfterSeconds *int64 `json:"spill_after_seconds"`
	QueueTTLSeconds   *int64 `json:"queue_ttl_seconds"`
	JobNeeds          *struct {
		CPUCores float64 `json:"cpu_cores"`
		MemoryMB int64   `json:"memory_mb"`
	} `json:"job_needs"`
	VMSize *struct {
		CPUs     int64 `json:"cpus"`
		MemoryMB int64 `json:"memory_mb"`
		SwapMB   int64 `json:"swap_mb"`
	} `json:"vm_size"`
	PrivateReposOnly bool `json:"private_repos_only"`
	KeepsPlace       bool `json:"keeps_place"`
	Image            *struct {
		ID string `json:"id"`
	} `json:"image"`
	Hosts []struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Priority int64  `json:"priority"`
	} `json:"hosts"`
}

type hostJSON struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	PlatformOS   *string  `json:"platform_os"`
	PlatformArch *string  `json:"platform_arch"`
	Connected    bool     `json:"connected"`
	Pools        []string `json:"pools"`
}
