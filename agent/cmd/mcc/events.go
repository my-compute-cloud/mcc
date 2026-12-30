package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// What went wrong in the cloud and when it was over, and where that is sent.

type eventView struct {
	ID        int64     `json:"id"`
	Type      string    `json:"type"`
	CreatedAt time.Time `json:"created_at"`
	Problem   struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Subject struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"subject"`
	} `json:"problem"`
}

func events(args []string) error {
	fs := flag.NewFlagSet("events", flag.ExitOnError)
	after := fs.Int64("after", -1, "only events after the one with this id")
	limit := fs.Int("limit", 100, "how many events at most")
	k, cancel, err := start(fs, args)
	if err != nil {
		return err
	}
	defer cancel()
	if err := k.need(0, "mcc events [--after ID] [--limit N]"); err != nil {
		return err
	}
	path := fmt.Sprintf("/api/v1/events?limit=%d", *limit)
	if *after >= 0 {
		path += fmt.Sprintf("&after=%d", *after)
	}
	var list []eventView
	if printed, err := k.get(path, &list); printed || err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Println("No events. They are recorded while the cloud has a subscription: mcc subscription create")
		return nil
	}
	table("ID\tWHEN\tEVENT\tPROBLEM\tABOUT\tMESSAGE", func(w io.Writer) {
		for _, e := range list {
			p := e.Problem
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\n", e.ID, ago(&e.CreatedAt), strings.TrimPrefix(e.Type, "problem."), p.Code, or(p.Subject.Name, p.Subject.Kind), p.Message)
		}
	})
	return nil
}

type subscriptionView struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Destination   string     `json:"destination"`
	Format        string     `json:"format"`
	Problems      []string   `json:"problems"`
	Secret        string     `json:"secret"`
	LastDelivered *time.Time `json:"last_delivered_at"`
	LastError     *string    `json:"last_error"`
}

func subscription(args []string) error {
	const create = "mcc subscription create NAME --url URL|- [--format json|slack] [--problem CODE]..."
	const usage = "mcc subscription list | create NAME --url URL|- [--format json|slack] [--problem CODE]... | test NAME | rm NAME"
	if len(args) == 0 {
		return errors.New("usage: " + usage)
	}
	fs := flag.NewFlagSet("subscription "+args[0], flag.ExitOnError)
	to := fs.String("url", "", "where to send events: a Slack incoming webhook, or an address of yours; - reads it from standard input")
	format := fs.String("format", "", "json or slack; without it, slack for hooks.slack.com and json for the rest")
	var codes scopeList
	fs.Var(&codes, "problem", "a problem's code to be told of; may be repeated. Without any: every error, and work that waits for a slot")
	k, cancel, err := start(fs, args[1:])
	if err != nil {
		return err
	}
	defer cancel()
	switch args[0] {
	case "list", "ls":
		var subs []subscriptionView
		if printed, err := k.get("/api/v1/subscriptions", &subs); printed || err != nil {
			return err
		}
		if len(subs) == 0 {
			fmt.Println("No subscriptions. Add one: " + create)
			return nil
		}
		table("NAME\tTO\tFORMAT\tPROBLEMS\tLAST DELIVERED\tLAST ERROR", func(w io.Writer) {
			for _, s := range subs {
				failed := ""
				if s.LastError != nil {
					failed = *s.LastError
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", s.Name, s.Destination, s.Format, or(strings.Join(s.Problems, ", "), "(default)"), ago(s.LastDelivered), failed)
			}
		})
		return nil
	case "create":
		if len(k.args) != 1 || *to == "" {
			return errors.New("usage: " + create)
		}
		// A Slack webhook's address is a secret, which need not go in the shell's history.
		if *to == "-" {
			b, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
			if err != nil {
				return err
			}
			*to = strings.TrimSpace(string(b))
		}
		body := map[string]any{"name": k.args[0], "url": *to}
		if *format != "" {
			body["format"] = *format
		}
		if len(codes) > 0 {
			body["problems"] = []string(codes)
		}
		var s subscriptionView
		if err := k.send(http.MethodPost, "/api/v1/subscriptions", body, &s); err != nil {
			return err
		}
		if k.json {
			return nil
		}
		fmt.Printf("Problems in this cloud are now sent to %s. To try it: mcc subscription test %s\n", s.Destination, s.Name)
		if s.Secret != "" {
			fmt.Printf("  Secret  %s\nThe secret is shown this once. Each delivery is signed with it; see the docs for how.\n", s.Secret)
		}
		return nil
	case "test":
		if err := k.need(1, "mcc subscription test NAME"); err != nil {
			return err
		}
		var out struct {
			Delivered bool    `json:"delivered"`
			Error     *string `json:"error"`
		}
		if err := k.send(http.MethodPost, "/api/v1/subscriptions/"+seg(k.args[0])+"/test", nil, &out); err != nil {
			return err
		}
		if !out.Delivered {
			reason := "no reason given"
			if out.Error != nil {
				reason = *out.Error
			}
			return fmt.Errorf("the test was not delivered: %s", reason)
		}
		if !k.json {
			fmt.Println("The test was delivered.")
		}
		return nil
	case "rm":
		if err := k.need(1, "mcc subscription rm NAME"); err != nil {
			return err
		}
		if err := k.send(http.MethodDelete, "/api/v1/subscriptions/"+seg(k.args[0]), nil, nil); err != nil {
			return err
		}
		if !k.json {
			fmt.Println("Removed the subscription.")
		}
		return nil
	}
	return errors.New("usage: " + usage)
}
