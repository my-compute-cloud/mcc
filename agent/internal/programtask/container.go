package programtask

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Local operator configuration only. No arbitrary runtime flags, writable host
// mounts, host network, socket forwarding, or host environment from a job.
type Container struct {
	Docker     string `json:"docker"`
	Image      string `json:"image"` // immutable local image ID
	Network    string `json:"network,omitempty"`
	AuthVolume string `json:"auth_volume,omitempty"`
}

var imageID = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
var runtimeID = regexp.MustCompile(`^[0-9a-f]{64}$`)
var resourceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

func (c *Container) validate() error {
	if !filepath.IsAbs(c.Docker) || !imageID.MatchString(c.Image) {
		return errors.New("container requires an absolute Docker CLI and immutable sha256 image ID")
	}
	if c.AuthVolume != "" && !resourceName.MatchString(c.AuthVolume) {
		return errors.New("invalid dedicated auth volume")
	}
	if c.Network != "" && c.Network != "none" &&
		(!strings.HasPrefix(c.Network, "mcc-task-") || !resourceName.MatchString(c.Network)) {
		return errors.New("use none or a dedicated mcc-task-* network")
	}
	return nil
}

const claimLabel = "cloud.mycompute.task-claim"

func (c *Container) command(w Target, claim string, deadline time.Time) []string {
	network := c.Network
	if network == "" {
		network = "none"
	}
	args := []string{c.Docker, "run", "--pull=never", "-i", "--name", "mcc-task-" + claim,
		"--label", claimLabel + "=" + claim, "--network", network, "--restart=no", "--read-only",
		"--cap-drop=ALL", "--cap-add=SETUID", "--cap-add=SETGID", "--security-opt=no-new-privileges",
		"--user=0:0", "--pids-limit=192", "--memory=1g", "--cpus=2", "--log-driver=none",
		"--tmpfs", "/work:rw,nosuid,nodev,size=512m,uid=65534,gid=65534,mode=0700",
		"--tmpfs", "/tmp:rw,nosuid,nodev,size=64m,mode=1777", "--workdir=/work", "--env", "HOME=/work",
		"--env", "MCC_TASK_ID", "--env", "MCC_TASK_METADATA_JSON",
		"--mount", "type=bind,source=" + w.Dir + ",target=/input,readonly,bind-propagation=rprivate,bind-recursive=readonly"}
	if c.AuthVolume != "" {
		args = append(args, "--mount", "type=volume,source="+c.AuthVolume+",target=/run/task-auth,readonly,volume-nocopy")
	}
	args = append(args, "--entrypoint=/usr/local/bin/mcc-task-init", c.Image, deadline.UTC().Format(time.RFC3339Nano))
	return append(args, w.Program...)
}

// Docker is the authority for the resource identity. A name collision must
// never let this worker remove another container. Missing after an ACK is OK.
func (c *Container) release(ctx context.Context, claim string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	docker := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, c.Docker, args...)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + os.Getenv("HOME")}
		return cmd
	}
	b, err := docker("container", "ls", "-aq", "--no-trunc",
		"--filter", "label="+claimLabel+"="+claim, "--filter", "name=^/mcc-task-"+claim+"$").Output()
	if err != nil {
		return fmt.Errorf("locate acknowledged task container: %w", err)
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return nil
	}
	if !runtimeID.MatchString(id) {
		return errors.New("unexpected container identity; refusing removal")
	}
	if err := docker("container", "rm", "-fv", id).Run(); err != nil {
		return fmt.Errorf("release acknowledged task container: %w", err)
	}
	return nil
}
