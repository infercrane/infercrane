package main

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"github.com/infercrane/infercrane/internal/config"
)

// deployNext is the next step after `start` or `models check` proposed a
// setup: the deploy command that works for this workspace, and what has to
// happen before it when the workspace has no compute to deploy on.
type deployNext struct {
	// First is what to do before the command; empty when nothing is missing.
	First string
	// Command is the deploy command for the spec file.
	Command string
	// Others names the workspace's further verified connections on the cloud.
	Others []string
}

// deployNextStep finds the deploy command for a spec on a cloud. The control
// plane's operator deploys on its own account, and so does a workspace the
// operator opened that cloud to. Every other workspace deploys on its own
// compute connection: the command names one, or First says to connect an
// account. When the control plane cannot say, the plain command is returned,
// because a hint must never fail the command that prints it.
func deployNextStep(ctx context.Context, cfg config.Config, file, cloud string) deployNext {
	plain := deployNext{Command: "infercrane deploy " + file + " --wait"}
	var identity struct {
		Principal struct {
			ID string `json:"id"`
		} `json:"principal"`
	}
	if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/whoami", "", nil, &identity); err != nil || identity.Principal.ID == "" || identity.Principal.ID == "bootstrap" {
		return plain
	}
	var connections struct {
		Data []struct {
			Name     string `json:"name"`
			Provider string `json:"provider"`
			Status   string `json:"status"`
		} `json:"data"`
	}
	if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/compute/connections", "", nil, &connections); err != nil {
		return plain
	}
	var verified []string
	for _, connection := range connections.Data {
		if connection.Provider == cloud && connection.Status == "verified" && connection.Name != "" {
			verified = append(verified, connection.Name)
		}
	}
	sort.Strings(verified)
	if len(verified) > 0 {
		return deployNext{Command: "infercrane deploy " + file + " --compute-connection " + verified[0] + " --wait", Others: verified[1:]}
	}
	var providers struct {
		Data []struct {
			ID             string `json:"id"`
			WorkspaceOwned bool   `json:"workspace_owned"`
		} `json:"data"`
	}
	if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/compute/providers", "", nil, &providers); err != nil {
		return plain
	}
	for _, provider := range providers.Data {
		if provider.ID == cloud && provider.WorkspaceOwned {
			return plain
		}
	}
	if cloud != "runpod" {
		return deployNext{
			First:   "This workspace has no compute of its own on " + cloud + ". Ask this control plane's operator to open it to your workspace, or run start again with --cloud runpod.",
			Command: plain.Command,
		}
	}
	where := "in the dashboard under Settings → Connections"
	if link := dashboardURL(cfg, "/settings/providers"); link != "" {
		where += " (" + link + ")"
	}
	return deployNext{
		First:   "Connect your RunPod account first, " + where + ". Deployments run on your own account.",
		Command: "infercrane deploy " + file + " --compute-connection LABEL --wait",
	}
}

// lines renders the step under "Next:". prepare is what still has to be run
// before the deploy command, such as writing the spec file; it may be empty.
func (next deployNext) lines(prepare string) string {
	var text strings.Builder
	switch {
	case next.First != "" && prepare != "":
		text.WriteString("Next: " + next.First + "\n      Then " + prepare + ", then " + next.Command)
	case next.First != "":
		text.WriteString("Next: " + next.First + "\n      Then: " + next.Command)
	case prepare != "":
		text.WriteString("Next: " + prepare + ", then " + next.Command)
	default:
		text.WriteString("Next: " + next.Command)
	}
	if len(next.Others) > 0 {
		text.WriteString("\n      Your other connections: " + strings.Join(next.Others, ", "))
	}
	return text.String()
}
