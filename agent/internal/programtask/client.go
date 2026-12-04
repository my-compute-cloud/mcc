// Package programtask is the opt-in, outbound program worker. It is not used
// by the ordinary service or by its VM/task execution paths.
package programtask

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/identity"
	"github.com/my-compute-cloud/mcc/agent/internal/pqtls"
)

const basePath = "/agent/v1/tasks/"

type client struct {
	config.State
	key  *identity.Identity
	http *http.Client
}

func newClient(s config.State, key *identity.Identity) (*client, error) {
	u, err := url.Parse(s.ServerURL)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" || s.HostID == "" {
		return nil, fmt.Errorf("invalid enrollment")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || ip.IsLoopback())) {
		return nil, fmt.Errorf("task worker requires HTTPS (except loopback)")
	}
	s.ServerURL = u.Scheme + "://" + u.Host
	return &client{s, key, &http.Client{Transport: pqtls.Transport(), Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (c *client) post(ctx context.Context, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ServerURL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-MCC-Host", c.HostID)
	req.Header.Set("X-MCC-Timestamp", ts)
	req.Header.Set("X-MCC-Signature", c.key.SignTask(ts, c.HostID, path, fmt.Sprintf("%x", sha256.Sum256(body))))
	res, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNoContent {
		return res.StatusCode, nil, nil
	}
	if res.StatusCode != http.StatusOK {
		return 0, nil, fmt.Errorf("task POST returned HTTP %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxJSON+1))
	if len(data) > maxJSON {
		return 0, nil, fmt.Errorf("task response too large")
	}
	return res.StatusCode, data, err
}
