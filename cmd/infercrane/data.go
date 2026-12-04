package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/infercrane/infercrane/internal/config"
	"github.com/infercrane/infercrane/internal/dataset"
)

const dataUsage = "usage: infercrane data list | inspect DIGEST | register MANIFEST | delete DIGEST [--with-upload] [--output human|json]"

type datasetView struct {
	ContentDigest      string          `json:"content_digest"`
	Name               string          `json:"name"`
	Kind               string          `json:"kind"`
	Records            int             `json:"records"`
	Manifest           json.RawMessage `json:"manifest"`
	RegisteredAt       time.Time       `json:"registered_at"`
	ExpiresAt          *time.Time      `json:"expires_at,omitempty"`
	Expired            bool            `json:"expired"`
	StoredByInferCrane bool            `json:"stored_by_infercrane"`
}

// dataCommand lists and manages the evaluation and training sets registered
// with the control plane. A registration is a manifest; the sets stay where
// you keep them.
func dataCommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) == 0 {
		return errors.New(dataUsage)
	}
	action := args[0]
	fs := newFlagSet("data " + action)
	output := fs.String("output", "human", "human or json")
	withUpload := fs.Bool("with-upload", false, "delete also removes the set's copy uploaded to InferCrane")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *withUpload && action != "delete" {
		return errors.New("--with-upload applies to data delete only")
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	switch action {
	case "list":
		if fs.NArg() != 0 {
			return errors.New(dataUsage)
		}
		var response struct {
			Data []datasetView `json:"data"`
		}
		if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/datasets", "", nil, &response); err != nil {
			return err
		}
		if *output == "json" {
			return printJSON(response)
		}
		if len(response.Data) == 0 {
			fmt.Println("No sets registered. Build one from your own traffic: infercrane evaluation set build --help")
			return nil
		}
		writer := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(writer, "NAME\tKIND\tRECORDS\tKEPT AT\tEXPIRES\tTEXT IN INFERCRANE\tDIGEST")
		for _, item := range response.Data {
			fmt.Fprintf(writer, "%s\t%s\t%d\t%s\t%s\t%s\t%s\n", item.Name, item.Kind, item.Records, datasetPlace(item.Manifest), datasetExpiry(item), yesNo(item.StoredByInferCrane), item.ContentDigest)
		}
		return writer.Flush()
	case "inspect", "delete":
		if fs.NArg() != 1 {
			return errors.New(dataUsage)
		}
		path := "/api/v1/datasets/" + url.PathEscape(fs.Arg(0))
		if action == "delete" && *withUpload {
			return deleteDatasetWithUpload(ctx, cfg, path, fs.Arg(0), *output)
		}
		if action == "delete" {
			if err := controlJSON(ctx, cfg, http.MethodDelete, path, "", nil, nil); err != nil {
				return err
			}
			if *output == "json" {
				return printJSON(map[string]any{"content_digest": fs.Arg(0), "deleted": true})
			}
			fmt.Printf("Registration %s deleted. The set's files are yours: delete them where you keep them.\n", fs.Arg(0))
			return nil
		}
		var response struct {
			Dataset datasetView `json:"dataset"`
		}
		if err := controlJSON(ctx, cfg, http.MethodGet, path, "", nil, &response); err != nil {
			return err
		}
		if *output == "json" {
			return printJSON(response.Dataset)
		}
		item := response.Dataset
		fmt.Printf("Set %s (%s)\nRecords     %d\nKept at     %s\nExpires     %s\nText in InferCrane  %s\nDigest      %s\nManifest\n%s\n", item.Name, item.Kind, item.Records, datasetPlace(item.Manifest), datasetExpiry(item), yesNo(item.StoredByInferCrane), item.ContentDigest, indentJSON(item.Manifest))
		return nil
	case "register":
		if fs.NArg() != 1 {
			return errors.New(dataUsage)
		}
		raw, err := os.ReadFile(fs.Arg(0))
		if err != nil {
			return err
		}
		// Check it here first, with the same rules the control plane applies.
		if _, err = dataset.DecodeManifest(raw); err != nil {
			return err
		}
		var response struct {
			Dataset datasetView `json:"dataset"`
			Created bool        `json:"created"`
		}
		if err = controlJSON(ctx, cfg, http.MethodPost, "/api/v1/datasets", "", rawRequestBody(raw), &response); err != nil {
			return err
		}
		if *output == "json" {
			return printJSON(response)
		}
		if !response.Created {
			fmt.Printf("Already registered %s (%s, %d records), %s. Its first registration stands, and so does its expiry (%s). No text was sent.\n",
				response.Dataset.Name, response.Dataset.Kind, response.Dataset.Records, response.Dataset.ContentDigest, datasetExpiry(response.Dataset))
			return nil
		}
		fmt.Printf("Registered %s (%s, %d records), %s. No text was sent.\n", response.Dataset.Name, response.Dataset.Kind, response.Dataset.Records, response.Dataset.ContentDigest)
		return nil
	default:
		return errors.New(dataUsage)
	}
}

func datasetPlace(raw json.RawMessage) string {
	var manifest struct {
		Location struct {
			URI string `json:"uri"`
		} `json:"location"`
	}
	if json.Unmarshal(raw, &manifest) != nil || manifest.Location.URI == "" {
		return "unknown"
	}
	return manifest.Location.URI
}

func datasetExpiry(item datasetView) string {
	switch {
	case item.ExpiresAt == nil:
		return "never"
	case item.Expired:
		return "expired " + item.ExpiresAt.Format(time.DateOnly)
	}
	return item.ExpiresAt.Format(time.DateOnly)
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

func indentJSON(raw json.RawMessage) string {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return string(raw)
	}
	pretty, _ := json.MarshalIndent(value, "  ", "  ")
	return "  " + strings.TrimSpace(string(pretty))
}

// deleteDatasetWithUpload deletes a registration and the set's copy uploaded
// to InferCrane in one step, and says what still names the set: those runs
// and policies wait until it is uploaded again.
func deleteDatasetWithUpload(ctx context.Context, cfg config.Config, path, digest, output string) error {
	var response struct {
		Removed struct {
			Registration bool `json:"registration"`
			UploadedCopy bool `json:"uploaded_copy"`
		} `json:"removed"`
		StillReferencedBy struct {
			RunsAwaitingApproval  int `json:"runs_awaiting_approval"`
			RunsInProgress        int `json:"runs_in_progress"`
			StayOptimizedPolicies int `json:"stay_optimized_policies"`
		} `json:"still_referenced_by"`
	}
	if err := controlJSON(ctx, cfg, http.MethodDelete, path+"?with_upload=true", "", nil, &response); err != nil {
		return err
	}
	if output == "json" {
		return printJSON(map[string]any{"content_digest": digest, "removed": response.Removed, "still_referenced_by": response.StillReferencedBy})
	}
	fmt.Printf("Registration %s and its copy uploaded to InferCrane deleted. The set's files are yours: delete them where you keep them.\n", digest)
	references := response.StillReferencedBy
	if total := references.RunsAwaitingApproval + references.RunsInProgress + references.StayOptimizedPolicies; total > 0 {
		fmt.Printf("Still naming the set: %d runs awaiting approval, %d runs in progress, %d Stay optimized policies. They wait until the set is uploaded again; finished runs keep their verdicts.\n", references.RunsAwaitingApproval, references.RunsInProgress, references.StayOptimizedPolicies)
	}
	return nil
}
