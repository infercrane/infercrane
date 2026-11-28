package curatedrecipe_test

import (
	"testing"

	"github.com/infercrane/infercrane/internal/curatedrecipe"
	"github.com/infercrane/infercrane/internal/optimizationcapability"
	"github.com/infercrane/infercrane/internal/support"
)

// Every starting setup deploys as written: its arguments are in vLLM's
// reviewed set, its engine environment is reviewed for its GPU, and its
// release has a pinned image.
func TestStartingSetupsDeployAsWritten(t *testing.T) {
	for _, setup := range curatedrecipe.StartingSetups() {
		profile := setup.Profile
		if err := optimizationcapability.ValidateEngineArgs(profile.Runtime, profile.RuntimeArgs); err != nil {
			t.Fatalf("%s: %v", setup.ID(), err)
		}
		if err := support.ValidateRuntimeEnv(profile.Runtime, profile.RuntimeVersion, profile.GPUHint, profile.Workload, profile.RuntimeEnv); err != nil {
			t.Fatalf("%s: %v", setup.ID(), err)
		}
		if _, ok := support.PinnedImage(profile.Runtime, profile.RuntimeVersion, "cuda"); !ok {
			t.Fatalf("%s: vLLM %s has no pinned image", setup.ID(), profile.RuntimeVersion)
		}
	}
}
