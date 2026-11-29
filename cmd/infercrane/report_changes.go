package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/infercrane/infercrane/internal/changereport"
	"github.com/infercrane/infercrane/internal/config"
)

// report changes prints the change report of a time window: every change
// InferCrane tried on the workspace's models, by outcome, with its recorded
// reason and the command that opens its evidence. It only reads the control
// API.

const reportChangesUsage = "usage: infercrane report changes [--since 24h|7d|TIME] [--until TIME] [--endpoint NAME] [--output text|json] [--json]"

func reportChangesCommand(ctx context.Context, args []string) error {
	fs := newFlagSet("report changes")
	since := fs.String("since", "", "where the window starts: how long ago (24h, 90m, 7d) or an RFC 3339 time; the last 24 hours by default")
	until := fs.String("until", "", "where the window ends, as an RFC 3339 time; now by default")
	endpoint := fs.String("endpoint", "", "only the changes of this endpoint or deployment")
	output := fs.String("output", "text", "text or json")
	asJSON := fs.Bool("json", false, "the same as --output json")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || (*output != "text" && *output != "json") {
		return errors.New(reportChangesUsage)
	}
	// The control plane decides the window; checking here only gives a
	// mistyped flag its answer before anything is sent.
	end := time.Now().UTC()
	if *until != "" {
		parsed, err := time.Parse(time.RFC3339, *until)
		if err != nil {
			return errors.New("--until must be an RFC 3339 time, such as 2026-11-29T09:00:00Z")
		}
		end = parsed
	}
	if *since != "" {
		if _, err := changereport.ParseSince(*since, end); err != nil {
			return errors.New("--since must be a length of time such as 24h or 7d, or an RFC 3339 time")
		}
	}
	cfg, err := config.LoadClient()
	if err != nil {
		return err
	}
	query := url.Values{}
	for name, value := range map[string]string{"since": *since, "until": *until, "endpoint": *endpoint} {
		if value != "" {
			query.Set(name, value)
		}
	}
	path := "/api/v1/changes"
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var raw json.RawMessage
	if err = controlJSON(ctx, cfg, http.MethodGet, path, "", nil, &raw); err != nil {
		return err
	}
	return writeChangeReport(os.Stdout, raw, *asJSON || *output == "json")
}

func writeChangeReport(stdout io.Writer, raw json.RawMessage, asJSON bool) error {
	var report changereport.Report
	if json.Unmarshal(raw, &report) != nil || report.SchemaVersion != changereport.SchemaVersion {
		return errors.New("the control plane returned an unsupported change report")
	}
	if asJSON {
		var indented bytes.Buffer
		if err := json.Indent(&indented, raw, "", "  "); err != nil {
			return fmt.Errorf("format report JSON: %w", err)
		}
		indented.WriteByte('\n')
		_, err := stdout.Write(indented.Bytes())
		return err
	}
	_, err := io.WriteString(stdout, changereport.Text(report))
	return err
}
