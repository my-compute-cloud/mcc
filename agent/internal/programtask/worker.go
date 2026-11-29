package programtask

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/identity"
)

var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var claimUUID = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)

type terminal struct {
	Claim    string  `json:"claim_id"`
	ExitCode *int    `json:"exit_code"`
	Stdout   string  `json:"stdout_base64"`
	Error    *string `json:"error"`
}

// Once handles at most one claim. The caller selects the enrollment; there
// are intentionally no cloud discovery, token, URL, executable or path
// overrides supplied by the remote job.
func Once(ctx context.Context, dir, target string, w Target) error {
	if w.Container != nil {
		for _, private := range []string{dir, os.Getenv("MCC_HOME")} {
			if private == "" {
				continue
			}
			p, err := filepath.EvalSymlinks(private)
			if err != nil {
				return err
			}
			if w.Dir == p || strings.HasPrefix(p, w.Dir+"/") || strings.HasPrefix(w.Dir, p+"/") {
				return errors.New("input directory must not overlap enrollment state")
			}
		}
	}
	state, err := config.LoadState(dir)
	if err != nil {
		return err
	}
	id, err := identity.Load(dir)
	if err != nil {
		return err
	}
	c, err := newClient(state, id)
	if err != nil {
		return err
	}
	return c.once(ctx, dir, target, w)
}

func (c *client) once(ctx context.Context, dir, target string, w Target) error {
	f, err := lock(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	path := filepath.Join(dir, "task-worker.json")
	b, err := os.ReadFile(path)
	var j journal
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := w.validate(); err != nil {
			return err
		}
		j = journal{Phase: "claiming", Host: c.HostID, Server: c.ServerURL, Target: target, Claim: uuid()}
		if w.Container != nil {
			j.Docker = w.Container.Docker
		}
		if err := j.save(path); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if err := decode(b, &j); err != nil {
			return fmt.Errorf("unreadable worker journal: %w", err)
		}
		if j.Host != c.HostID || j.Server != c.ServerURL || j.Target != target || !claimUUID.MatchString(j.Claim) {
			return errors.New("journal does not match enrollment/target or has invalid claim")
		}
		if (j.Docker != "") != (w.Container != nil) || (w.Container != nil && j.Docker != w.Container.Docker) {
			return errors.New("restore the original container runtime before recovery")
		}
	}
	t := terminal{Claim: j.Claim}
	var runErr error
	switch j.Phase {
	case "claiming":
		if j.Task != "" || j.Body != nil {
			return errors.New("invalid claiming journal")
		}
		if err := w.validate(); err != nil {
			return err
		}
		body, _ := json.Marshal(map[string]string{"program": target, "claim_id": j.Claim})
		status, raw, err := c.post(ctx, basePath+"claim", body)
		if err != nil {
			return err
		}
		if status == http.StatusNoContent {
			return clear(path)
		}
		var envelope struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil || !safeID.MatchString(envelope.ID) {
			return errors.New("claim response has no safe task id")
		}
		j.Task, j.Phase = envelope.ID, "started"
		if err := j.save(path); err != nil {
			return err
		}
		var run task
		if err := decode(raw, &run); err != nil {
			runErr = errors.New("invalid claim response")
		} else {
			var out []byte
			var code int
			out, code, runErr = execute(ctx, run, target, w, j.Claim)
			if runErr == nil {
				t.ExitCode = &code
				t.Stdout = base64.StdEncoding.EncodeToString(out)
			}
		}
	case "started":
		if !safeID.MatchString(j.Task) || j.Body != nil {
			return errors.New("invalid started journal")
		}
		runErr = errors.New("worker interrupted; task not restarted")
	case "terminal":
		return c.report(ctx, path, j, w)
	default:
		return errors.New("invalid worker journal phase")
	}
	if runErr != nil {
		msg := runErr.Error()
		t.Error = &msg
	}
	j.Body, err = json.Marshal(t)
	if err != nil {
		return err
	}
	j.Phase = "terminal"
	if err := j.save(path); err != nil {
		return err
	}
	return c.report(ctx, path, j, w)
}

func (c *client) report(ctx context.Context, path string, j journal, w Target) error {
	var t terminal
	if !safeID.MatchString(j.Task) || decode(j.Body, &t) != nil || t.Claim != j.Claim || (t.Error == nil) == (t.ExitCode == nil) ||
		(t.Error != nil && *t.Error == "") || (t.ExitCode != nil && (*t.ExitCode < 0 || *t.ExitCode > 255)) {
		return errors.New("invalid terminal journal")
	}
	if _, err := decoded(t.Stdout, maxOutput); err != nil {
		return errors.New("invalid terminal stdout")
	}
	status, _, err := c.post(ctx, basePath+j.Task+"/terminal", j.Body)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent {
		return fmt.Errorf("terminal report not acknowledged (HTTP %d)", status)
	}
	if j.Docker != "" {
		if err := w.Container.release(ctx, j.Claim); err != nil {
			return err
		}
	}
	return clear(path)
}
