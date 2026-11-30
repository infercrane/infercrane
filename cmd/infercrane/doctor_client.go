package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/infercrane/infercrane/internal/config"
	"github.com/infercrane/infercrane/internal/doctor"
)

// doctorReport is what `infercrane doctor` prints with --output json. Checks
// starts with this machine's own checks (config, reachability, sign-in,
// workspace); the control plane's own checks follow only when it returned
// them, which it does for its operator alone.
type doctorReport struct {
	Ready        bool                `json:"ready"`
	Checks       []doctor.Check      `json:"checks"`
	Capabilities []doctor.Capability `json:"capabilities,omitempty"`
	// ServerChecks is "included", "operator_only" (this principal may not
	// read them), "unavailable" (the control plane did not return them), or
	// "not_run" (no reachable, signed-in control plane).
	ServerChecks string `json:"server_checks"`
	// NotChecked names what this run could not check, in plain words.
	NotChecked []string `json:"not_checked,omitempty"`
}

const (
	serverChecksIncluded     = "included"
	serverChecksOperatorOnly = "operator_only"
	serverChecksUnavailable  = "unavailable"
	serverChecksNotRun       = "not_run"
)

// isLocalControlPlane reports whether the control plane runs on this machine.
func isLocalControlPlane(controlURL string) bool {
	parsed, err := url.Parse(controlURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// clientDoctorChecks checks what the CLI itself depends on. It never needs a
// credential to run; a missing or refused one is a failed check.
func clientDoctorChecks(ctx context.Context, cfg config.Config) (checks []doctor.Check, signedIn bool) {
	path, pathErr := config.ClientConfigPath()
	settings, settingsErr := config.ClientConfiguration()
	switch {
	case pathErr != nil || settingsErr != nil:
		err := settingsErr
		if pathErr != nil {
			err = pathErr
		}
		checks = append(checks, doctor.Check{Name: "CLI config", Status: doctor.Fail, Message: err.Error(), Remediation: "Fix or move the config file, then run infercrane login."})
	case len(settings.Contexts) == 0:
		checks = append(checks, doctor.Check{Name: "CLI config", Status: doctor.Pass, Message: "No saved context in " + path + "; using " + cfg.ControlURL})
	default:
		// A named context that does not exist failed before doctor ran.
		checks = append(checks, doctor.Check{Name: "CLI config", Status: doctor.Pass, Message: "Context " + cfg.ClientContextName + " in " + path})
	}

	reach := cfg
	reach.APIKey = ""
	if err := controlJSON(ctx, reach, http.MethodGet, "/livez", "", nil, nil); err != nil {
		var controlErr *ControlError
		if !errors.As(err, &controlErr) {
			checks = append(checks, doctor.Check{Name: "Control plane", Status: doctor.Fail, Message: cfg.ControlURL + " is unreachable", Remediation: "Check the network, or point the CLI at another control plane with --url on login, INFERCRANE_URL, or --context."})
			return checks, false
		}
	}
	where := "the hosted service"
	if isLocalControlPlane(cfg.ControlURL) {
		where = "a control plane on this machine"
	} else if strings.TrimRight(cfg.ControlURL, "/") != config.HostedControlURL {
		where = "a self-hosted control plane"
	}
	checks = append(checks, doctor.Check{Name: "Control plane", Status: doctor.Pass, Message: cfg.ControlURL + " answered (" + where + ")"})

	if cfg.APIKey == "" {
		checks = append(checks, doctor.Check{Name: "Signed in", Status: doctor.Fail, Message: "No key for context " + cfg.ClientContextName, Remediation: "Run infercrane login, or set INFERCRANE_API_KEY."})
		return checks, false
	}
	var identity struct {
		Principal struct {
			ID       string `json:"id"`
			TenantID string `json:"tenant_id"`
			Name     string `json:"name"`
			Role     string `json:"role"`
		} `json:"principal"`
	}
	if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/whoami", "", nil, &identity); err != nil {
		var controlErr *ControlError
		if errors.As(err, &controlErr) && (controlErr.StatusCode == http.StatusUnauthorized || controlErr.StatusCode == http.StatusForbidden) {
			checks = append(checks, doctor.Check{Name: "Signed in", Status: doctor.Fail, Message: "The control plane refused the key from " + credentialSourceLabel(cfg), Remediation: "Run infercrane login to get a new key."})
		} else {
			checks = append(checks, doctor.Check{Name: "Signed in", Status: doctor.Fail, Message: "Sign-in could not be checked: " + err.Error(), Remediation: "Run infercrane whoami to retry."})
		}
		return checks, false
	}
	checks = append(checks, doctor.Check{Name: "Signed in", Status: doctor.Pass, Message: fmt.Sprintf("%s (%s), key from %s", identity.Principal.Name, identity.Principal.Role, credentialSourceLabel(cfg))})
	if identity.Principal.TenantID == "" {
		checks = append(checks, doctor.Check{Name: "Workspace", Status: doctor.Warn, Message: "The control plane named no workspace for this key"})
	} else {
		checks = append(checks, doctor.Check{Name: "Workspace", Status: doctor.Pass, Message: identity.Principal.TenantID})
	}
	return checks, true
}

func credentialSourceLabel(cfg config.Config) string {
	if cfg.CredentialSource == "" {
		return "an unknown source"
	}
	return cfg.CredentialSource
}

func doctorCommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return endpointDoctorCommand(ctx, cfg, args)
	}
	fs := newFlagSet("doctor")
	output := fs.String("output", "human", "human or json")
	cloud := fs.Bool("cloud", false, "operator only: also validate SkyPilot cloud credentials")
	gpu := fs.String("gpu", "", "GPU type used by the optional cloud capacity probe")
	serverless := fs.Bool("serverless", false, "operator only: also validate RunPod Serverless credentials and template")
	aws := fs.Bool("aws", false, "operator only: also validate the configured AWS BYOC role")
	gcp := fs.Bool("gcp", false, "operator only: also validate the configured GCP BYOC identity")
	kubernetes := fs.Bool("kubernetes", false, "operator only: also validate the configured Kubernetes provider")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	if *gpu != "" && !*cloud {
		return errors.New("--gpu requires --cloud")
	}
	if cfg.ClientContextName == "" {
		cfg.ClientContextName = "default"
	}
	checks, signedIn := clientDoctorChecks(ctx, cfg)
	report := doctorReport{Checks: checks, ServerChecks: serverChecksNotRun}
	if signedIn {
		query := url.Values{}
		query.Set("cloud", fmt.Sprint(*cloud))
		query.Set("serverless", fmt.Sprint(*serverless))
		query.Set("aws", fmt.Sprint(*aws))
		query.Set("gcp", fmt.Sprint(*gcp))
		query.Set("kubernetes", fmt.Sprint(*kubernetes))
		if *gpu != "" {
			query.Set("gpu", *gpu)
		}
		var server doctor.Report
		err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/doctor?"+query.Encode(), "", nil, &server)
		var controlErr *ControlError
		switch {
		case err == nil:
			report.ServerChecks = serverChecksIncluded
			report.Checks = append(report.Checks, server.Checks...)
			report.Capabilities = server.Capabilities
		case errors.As(err, &controlErr) && controlErr.StatusCode == http.StatusForbidden && controlErr.Code == "diagnostics_operator_only":
			report.ServerChecks = serverChecksOperatorOnly
		default:
			report.ServerChecks = serverChecksUnavailable
			report.Checks = append(report.Checks, doctor.Check{Name: "Server checks", Status: doctor.Warn, Message: "The control plane's own checks could not be read: " + err.Error()})
		}
	}
	switch report.ServerChecks {
	case serverChecksOperatorOnly:
		report.NotChecked = append(report.NotChecked, "The control plane's own database, router, and provider accounts: its operator checks them.")
		if *cloud || *serverless || *aws || *gcp || *kubernetes {
			report.NotChecked = append(report.NotChecked, "--cloud, --serverless, --aws, --gcp, and --kubernetes check the operator's provider credentials and run only for the operator.")
		}
	case serverChecksUnavailable:
		report.NotChecked = append(report.NotChecked, "The control plane's own checks: it did not return them.")
	case serverChecksNotRun:
		report.NotChecked = append(report.NotChecked, "The control plane's own checks: sign in first.")
	}
	report.NotChecked = append(report.NotChecked, "Your endpoints: run infercrane doctor ENDPOINT for one.")
	report.Ready = true
	for _, check := range report.Checks {
		if check.Status == doctor.Fail {
			report.Ready = false
		}
	}
	if *output == "json" {
		encoded, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(encoded))
	} else {
		for _, check := range report.Checks {
			fmt.Printf("%-5s %-20s %s\n", strings.ToUpper(string(check.Status)), check.Name, check.Message)
			if check.Remediation != "" {
				fmt.Printf("      Fix: %s\n", check.Remediation)
			}
		}
		if len(report.Capabilities) > 0 {
			fmt.Println("\nProvider capabilities")
			for _, capability := range report.Capabilities {
				fmt.Printf("%-10s %-24s %-11s %s\n", capability.Adapter, capability.Name, strings.ToUpper(capability.State), capability.Detail)
			}
		}
		fmt.Println("\nNot checked")
		for _, item := range report.NotChecked {
			fmt.Println("  " + item)
		}
	}
	if !report.Ready {
		return errors.New("doctor found required checks that need attention")
	}
	return nil
}

// loadDoctorConfig resolves the selected context without requiring a key, so
// doctor can report a missing sign-in as a check instead of failing first. A
// named context that does not exist, or a key in the environment with no
// control plane named, fails here, before any request.
func loadDoctorConfig() (config.Config, error) {
	return config.LoadClientTarget(os.Getenv("INFERCRANE_CONTEXT"))
}
