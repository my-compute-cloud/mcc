// Command mcc-tailnet-broker runs next to a headscale server and makes the one kind of key MCC's
// control plane may ask for: tagged, single-use, short-lived (docs/tailnet.md).
//
// Configured by environment:
//
//	BROKER_TOKEN, BROKER_TOKEN_FILE      what the control plane presents (32 characters or more)
//	HEADSCALE_API_KEY, _FILE             headscale's API key
//	HEADSCALE_URL                        headscale's API; default http://127.0.0.1:8080
//	BROKER_LISTEN                        default :$PORT, or :8090
//	BROKER_TAGS                          default tag:mcc-host,tag:mcc-job:ephemeral
//	BROKER_KEYS_PER_MINUTE               default 30
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/tailbroker"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("broker stopped", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	token, err := secret("BROKER_TOKEN")
	if err != nil {
		return err
	}
	apiKey, err := secret("HEADSCALE_API_KEY")
	if err != nil {
		return err
	}
	tags, err := parseTags(envOr("BROKER_TAGS", "tag:mcc-host,tag:mcc-job:ephemeral"))
	if err != nil {
		return err
	}
	perMinute, _ := strconv.Atoi(os.Getenv("BROKER_KEYS_PER_MINUTE"))
	b, err := tailbroker.New(tailbroker.Config{
		HeadscaleURL: envOr("HEADSCALE_URL", "http://127.0.0.1:8080"),
		APIKey:       apiKey,
		Token:        token,
		Tags:         tags,
		PerMinute:    perMinute,
		Log:          log,
	})
	if err != nil {
		return err
	}
	listen := os.Getenv("BROKER_LISTEN")
	if listen == "" {
		listen = ":" + envOr("PORT", "8090")
	}
	srv := &http.Server{Addr: listen, Handler: b, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	log.Info("broker listening", "addr", listen)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// secret reads NAME, or the file NAME_FILE names.
func secret(name string) (string, error) {
	if v := os.Getenv(name); v != "" {
		return v, nil
	}
	if path := os.Getenv(name + "_FILE"); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("%s_FILE: %w", name, err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	return "", fmt.Errorf("set %s or %s_FILE", name, name)
}

// parseTags reads "tag:a,tag:b:ephemeral".
func parseTags(s string) ([]tailbroker.Tag, error) {
	var out []tailbroker.Tag
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, eph := strings.CutSuffix(part, ":ephemeral")
		out = append(out, tailbroker.Tag{Name: name, Ephemeral: eph})
	}
	if len(out) == 0 {
		return nil, errors.New("BROKER_TAGS names no tags")
	}
	return out, nil
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
