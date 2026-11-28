package curatedrecipe_test

import (
	"os"
	"strings"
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

// A measured setup ran the image it deploys: its receipt names the digest it
// ran, and that digest is the pinned list or one of the list's platform
// images. The Qwen3-8B L4 receipt ran the amd64 image of the pinned list.
func TestMeasuredSetupsRanTheImageTheyDeploy(t *testing.T) {
	measured := 0
	for _, setup := range curatedrecipe.StartingSetups() {
		source := setup.Profile.Starting.Source
		if source.Kind != curatedrecipe.SourceMeasuredByInferCrane {
			continue
		}
		measured++
		pinned, ok := support.PinnedImage(setup.Profile.Runtime, setup.Profile.RuntimeVersion, "cuda")
		if !ok {
			t.Fatalf("%s: no pinned image", setup.ID())
		}
		_, ran, _ := strings.Cut(source.MeasuredImage, "@")
		_, list, _ := strings.Cut(pinned.Image, "@")
		platform := ""
		for name, digest := range pinned.Platforms {
			if digest == ran {
				platform = name
			}
		}
		if ran != list && platform == "" {
			t.Fatalf("%s: the receipt ran %s, which is neither the pinned list %s nor one of its platform images %v", setup.ID(), ran, list, pinned.Platforms)
		}
		if platform != "" && (platform != "linux/amd64" || !strings.Contains(source.MeasuredImageNote, "amd64 image of the list")) {
			t.Fatalf("%s: the note does not say which platform image ran: %q", setup.ID(), source.MeasuredImageNote)
		}
		receipt, err := os.ReadFile("../../docs/" + strings.TrimPrefix(source.ReceiptURL, "https://github.com/infercrane/infercrane/blob/main/docs/"))
		if err != nil || !strings.Contains(string(receipt), ran) {
			t.Fatalf("%s: the receipt does not name %s (err %v)", setup.ID(), ran, err)
		}
	}
	if measured != 2 {
		t.Fatalf("%d measured setups", measured)
	}
}
