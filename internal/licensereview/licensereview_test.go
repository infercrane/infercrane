package licensereview

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/checkpointcatalog"
)

// The built-in registry serves model weights under exactly the licences the
// checkpoint catalog approves, so the two never disagree on what can serve.
func TestModelWeightsMatchTheCheckpointCatalogPolicy(t *testing.T) {
	raw, err := os.ReadFile("../checkpointcatalog/policy.json")
	if err != nil {
		t.Fatal(err)
	}
	policy, _, err := checkpointcatalog.DecodePolicy(raw)
	if err != nil {
		t.Fatal(err)
	}
	var approved []string
	for _, rule := range policy.ApprovedLicenses {
		approved = append(approved, rule.SPDX)
	}
	reviewed := Default().Reviewed(UseModelWeights)
	slices.Sort(approved)
	slices.Sort(reviewed)
	if !slices.Equal(approved, reviewed) {
		t.Fatalf("model-weights licences %v differ from the checkpoint catalog's approved licences %v", reviewed, approved)
	}
}

func TestDefaultRegistryAllows(t *testing.T) {
	registry := Default()
	for _, test := range []struct {
		id   string
		use  Use
		want bool
	}{
		{"Apache-2.0", UseModelWeights, true},
		{"apache-2.0", UseTeacherOutputs, true},
		{"MIT", UseDatasetTraining, true},
		{"CC-BY-4.0", UseDatasetTraining, true},
		{"CC-BY-4.0", UseModelWeights, false},
		{"CC-BY-SA-4.0", UseDatasetEvaluation, true},
		{"CC-BY-SA-4.0", UseDatasetTraining, false},
		{"CC-BY-NC-4.0", UseDatasetEvaluation, false},
		{"LicenseRef-Llama-3.1", UseModelWeights, false},
		{"other", UseModelWeights, false},
	} {
		if _, got := registry.Allows(test.id, test.use); got != test.want {
			t.Errorf("Allows(%s, %s) = %v, want %v", test.id, test.use, got, test.want)
		}
	}
	apache, _ := registry.Allows("Apache-2.0", UseModelWeights)
	if len(apache.Obligations) == 0 || apache.Obligations[0].When != WhenDistribution || apache.Obligations[0].Record != "" {
		t.Fatalf("Apache-2.0 should record its notice duty, needing no customer record: %+v", apache.Obligations)
	}
}

// A licence with conditions is data like any other: its obligations name the
// customer's record they need. This entry is an example of the format, not a
// review of any real licence.
func TestConditionalLicenseIsData(t *testing.T) {
	registry := Default()
	registry.Licenses = append(registry.Licenses, License{
		ID: "LicenseRef-Example-Community", Name: "Example community licence", TextURL: "https://example.com/LICENSE", ReadOn: "2026-11-26",
		ReviewedFor: []Use{UseModelWeights},
		Obligations: []Obligation{
			{ID: "hosting-agreement", When: WhenHostingAsAService, Text: "Hosting the model as a service for others needs the licensor's agreement.", Record: "licensor-hosting-agreement"},
			{ID: "name-derivatives", When: WhenNamingDerivatives, Text: "Name derived models as the licence asks."},
		},
	})
	raw, err := json.Marshal(registry)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(raw)
	if err != nil {
		t.Fatalf("a conditional licence must decode: %v", err)
	}
	license, ok := decoded.Allows("LicenseRef-Example-Community", UseModelWeights)
	if !ok || license.Obligations[0].Record != "licensor-hosting-agreement" {
		t.Fatalf("the conditional licence lost its obligations: %+v %v", license, ok)
	}
}

func TestRefusedRegistries(t *testing.T) {
	cases := map[string]struct {
		edit func(*Registry)
		want string
	}{
		"wrong schema":        {func(r *Registry) { r.SchemaVersion = "v0" }, "schema"},
		"no review date":      {func(r *Registry) { r.ReviewedAt = "today" }, "date of their review"},
		"duplicate":           {func(r *Registry) { r.Licenses = append(r.Licenses, r.Licenses[0]) }, "reviewed twice"},
		"http text":           {func(r *Registry) { r.Licenses[0].TextURL = "http://www.apache.org/licenses/LICENSE-2.0" }, "https URL"},
		"no read date":        {func(r *Registry) { r.Licenses[0].ReadOn = "" }, "date its text was read"},
		"unknown use":         {func(r *Registry) { r.Licenses[0].ReviewedFor = []Use{"resale"} }, "unknown or repeated use"},
		"nothing reviewed":    {func(r *Registry) { r.Licenses[0].ReviewedFor = nil }, "what it was reviewed for"},
		"unknown when":        {func(r *Registry) { r.Licenses[0].Obligations[0].When = "sometimes" }, "applies"},
		"empty obligation":    {func(r *Registry) { r.Licenses[0].Obligations[0].Text = " " }, "says what it asks"},
		"record not an id":    {func(r *Registry) { r.Licenses[0].Obligations[0].Record = "Has Agreement" }, "lowercase id"},
		"identifier spaces":   {func(r *Registry) { r.Licenses[0].ID = "Apache 2.0" }, "identifier"},
		"repeated obligation": {func(r *Registry) { r.Licenses[2].Obligations[1].ID = r.Licenses[2].Obligations[0].ID }, "distinct"},
	}
	for name, test := range cases {
		registry := Default()
		test.edit(&registry)
		if err := registry.Validate(); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: got %v, want an error containing %q", name, err, test.want)
		}
	}
	if _, err := Decode([]byte(`{"schema_version":"infercrane.dev/reviewed-licenses/v1","reviewed_at":"2026-11-26","licenses":[],"verdict":"ok"}`)); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unknown fields must be refused, got %v", err)
	}
}

// A licence read and recorded with its permissions is admitted for nothing
// until a separate decision adds a use, and says it is not legal advice.
func TestRecordedLicencesAdmitNothingAndSayTheyAreNotAdvice(t *testing.T) {
	registry := Default()
	recorded := map[string]bool{}
	for _, license := range registry.Licenses {
		if license.Permissions == nil {
			continue
		}
		recorded[license.ID] = true
		if len(license.ReviewedFor) != 0 {
			t.Errorf("%s is recorded but admitted for %v", license.ID, license.ReviewedFor)
		}
		if !strings.Contains(strings.ToLower(license.Disclaimer), "not legal advice") {
			t.Errorf("%s does not say it is not legal advice", license.ID)
		}
		for _, use := range uses {
			if _, ok := registry.Allows(license.ID, use); ok {
				t.Errorf("%s admits %s", license.ID, use)
			}
		}
	}
	for _, id := range []string{"LicenseRef-GLM-5.3", "LicenseRef-MiniMax-Community", "LicenseRef-Llama-4-Community", "LicenseRef-Llama-3.3-Community", "LicenseRef-Llama-3.1-Community", "LicenseRef-Qwen-Community-1.0"} {
		if !recorded[id] {
			t.Errorf("%s is not recorded", id)
		}
	}
	qwen := registry.Licenses[slices.IndexFunc(registry.Licenses, func(license License) bool { return license.ID == "LicenseRef-Qwen-Community-1.0" })]
	if qwen.Permissions.HostedAPI.Status != PermissionNeedsAgreement || qwen.Permissions.PublishingOutputs.Status != PermissionNeedsAgreement || qwen.Permissions.CustomerAccount.Status != PermissionConditions {
		t.Fatalf("Qwen Community 1.0 permissions = %+v", qwen.Permissions)
	}
}

func TestPermissionRules(t *testing.T) {
	recorded := func() Registry {
		registry := Default()
		for index := range registry.Licenses {
			if registry.Licenses[index].ID == "LicenseRef-MiniMax-Community" {
				registry.Licenses = []License{registry.Licenses[index]}
				return registry
			}
		}
		t.Fatal("MiniMax entry missing")
		return Registry{}
	}
	cases := map[string]struct {
		edit func(*License)
		want string
	}{
		"no disclaimer":        {func(l *License) { l.Disclaimer = "" }, "not legal advice"},
		"unknown status":       {func(l *License) { l.Permissions.HostedAPI.Status = "probably" }, "is one of"},
		"no note":              {func(l *License) { l.Permissions.CustomerAccount.Note = " " }, "says why"},
		"unknown and unquoted": {func(l *License) { l.Permissions.PublishingOutputs.Clause = "" }, "quotes the unclear clause"},
		"long quote":           {func(l *License) { l.Permissions.HostedAPI.Clause = strings.Repeat("word ", 40) }, "quotes at most"},
		"nothing at all":       {func(l *License) { l.Permissions = nil }, "what it was reviewed for"},
	}
	for name, test := range cases {
		registry := recorded()
		permissions := *registry.Licenses[0].Permissions
		registry.Licenses[0].Permissions = &permissions
		test.edit(&registry.Licenses[0])
		if err := registry.Validate(); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: got %v, want an error containing %q", name, err, test.want)
		}
	}
}
