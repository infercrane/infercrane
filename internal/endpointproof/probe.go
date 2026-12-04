package endpointproof

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

// probe asks a server what it serves (GET /v1/models) and, where it says,
// which engine version runs it (vLLM's GET /version). Each answer is
// recorded as the server reported it. A server that does not answer is not an
// error here: the measurement decides whether it can be measured.
func probe(ctx context.Context, deps Deps, role string, endpoint Endpoint) Setup {
	setup := Setup{Role: role, Endpoint: endpoint.URL, Model: endpoint.Model}
	client := deps.HTTP
	if client == nil {
		client = &http.Client{Timeout: probeTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	var models struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := getJSON(ctx, client, endpoint, "/v1/models", &models); err != nil {
		setup.ProbeNotes = append(setup.ProbeNotes, "the served models are unknown: "+err.Error())
	} else {
		for _, model := range models.Data {
			if id := strings.TrimSpace(model.ID); id != "" && len(setup.ServedModels) < 32 {
				setup.ServedModels = append(setup.ServedModels, boundedText(id))
			}
		}
		if len(setup.ServedModels) > 0 && !slices.Contains(setup.ServedModels, endpoint.Model) {
			setup.ProbeNotes = append(setup.ProbeNotes, fmt.Sprintf("the server does not list %s among the models it serves", endpoint.Model))
		}
	}
	var version struct {
		Version string `json:"version"`
	}
	if getJSON(ctx, client, endpoint, "/version", &version) == nil && strings.TrimSpace(version.Version) != "" {
		setup.EngineSays = boundedText(strings.TrimSpace(version.Version))
	}
	return setup
}

func getJSON(ctx context.Context, client *http.Client, endpoint Endpoint, path string, into any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.URL+path, nil)
	if err != nil {
		return err
	}
	if endpoint.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+endpoint.APIKey)
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("GET %s did not answer", path)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s answered HTTP %d", path, response.StatusCode)
	}
	if err = json.NewDecoder(io.LimitReader(response.Body, probeBodyLimit)).Decode(into); err != nil {
		return fmt.Errorf("GET %s did not answer JSON", path)
	}
	return nil
}
