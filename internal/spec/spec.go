package spec

import (
	"bytes"
	"fmt"
	"os"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/kerneltuning"
	"github.com/infercrane/infercrane/internal/modelimport"
	"github.com/infercrane/infercrane/internal/optimizationcapability"
	"github.com/infercrane/infercrane/internal/runtimecontract"
	"github.com/infercrane/infercrane/internal/servingcontract"
	"github.com/infercrane/infercrane/internal/support"
	"gopkg.in/yaml.v3"
)

type Deployment struct {
	APIVersion string `yaml:"apiVersion,omitempty"`
	Kind       string `yaml:"kind,omitempty"`
	Name       string `yaml:"name"`
	Endpoint   string `yaml:"endpoint,omitempty"`
	Model      struct {
		ID       string `yaml:"id"`
		Revision string `yaml:"revision"`
		// SecretReferenceID names the workspace secret with the Hugging Face
		// token for a private or gated model; the provider delivers it.
		SecretReferenceID string `yaml:"secret_reference_id,omitempty"`
		// Adapters lists the LoRA adapter served on the model, pinned by commit
		// or imported manifest digest.
		Adapters []domain.ModelAdapter `yaml:"adapters,omitempty"`
	} `yaml:"model"`
	Runtime struct {
		Engine  string   `yaml:"engine"`
		Version string   `yaml:"version"`
		Args    []string `yaml:"args"`
		// Env is a small set of reviewed engine switches (support.EngineEnvironment).
		Env      map[string]string        `yaml:"env,omitempty"`
		Workload runtimecontract.Workload `yaml:"workload"`
		// KernelConfigs is the engine's own kernels tuned for this GPU and
		// workload, as data the engine reads (internal/kerneltuning).
		KernelConfigs *domain.KernelConfigSet `yaml:"kernel_configs,omitempty"`
	} `yaml:"runtime"`
	Compute struct {
		Mode string `yaml:"mode"`
	} `yaml:"compute"`
	Resources struct {
		GPU      string `yaml:"gpu"`
		GPUCount int    `yaml:"gpu_count,omitempty"`
	} `yaml:"resources"`
	Provider struct {
		Cloud   string `yaml:"cloud"`
		Adapter string `yaml:"adapter,omitempty"`
		Region  string `yaml:"region"`
	} `yaml:"provider"`
	Scaling struct {
		MinReplicas int `yaml:"min_replicas"`
		MaxReplicas int `yaml:"max_replicas"`
	} `yaml:"scaling"`
	Routing struct {
		Strategy string `yaml:"strategy"`
	} `yaml:"routing"`
	Serving servingcontract.Topology `yaml:"serving"`
}

func Load(path string) (Deployment, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Deployment{}, fmt.Errorf("read deployment file: %w", err)
	}
	var out Deployment
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err = decoder.Decode(&out); err != nil {
		return out, fmt.Errorf("parse deployment file: %w", err)
	}
	return Normalize(out)
}

// Normalize applies a DeploymentSpec file's defaults and checks to a spec
// built in memory, as Load does to one read from a file. A built-in
// runtime's image must be left empty, as in a file, so it is checked
// against the pinned release instead of being taken for an image the
// operator pinned.
func Normalize(out Deployment) (Deployment, error) {
	if out.APIVersion == "" {
		out.APIVersion = "infercrane.dev/v1"
	}
	if out.Kind == "" {
		out.Kind = "Deployment"
	}
	if out.APIVersion != "infercrane.dev/v1" || out.Kind != "Deployment" {
		return out, fmt.Errorf("DeploymentSpec must use apiVersion infercrane.dev/v1 and kind Deployment")
	}
	if out.Runtime.Engine == "" {
		out.Runtime.Engine = "vllm"
	}
	pinnedImage := out.Runtime.Workload.Empty()
	out.Runtime.Workload = support.NormalizeWorkload(out.Runtime.Engine, out.Runtime.Version, out.Resources.GPU, out.Runtime.Workload)
	if out.Compute.Mode == "" {
		out.Compute.Mode = "elastic"
	}
	if out.Compute.Mode != "elastic" && out.Compute.Mode != "serverless" {
		return out, fmt.Errorf("compute.mode must be elastic or serverless")
	}
	if out.Compute.Mode == "elastic" && out.Scaling.MinReplicas == 0 {
		out.Scaling.MinReplicas = 1
	}
	if out.Scaling.MaxReplicas == 0 {
		out.Scaling.MaxReplicas = 1
	}
	if out.Routing.Strategy == "" {
		out.Routing.Strategy = "round-robin"
	}
	if out.Name == "" || out.Model.ID == "" || out.Resources.GPU == "" || out.Provider.Cloud == "" {
		return out, fmt.Errorf("name, model.id, resources.gpu, and provider.cloud are required")
	}
	if out.Resources.GPUCount == 0 {
		out.Resources.GPUCount = 1
	}
	if out.Resources.GPUCount < 1 || out.Resources.GPUCount > 1024 {
		return out, fmt.Errorf("resources.gpu_count must be between 1 and 1024")
	}
	if out.Compute.Mode == "serverless" && out.Resources.GPUCount != 1 {
		return out, fmt.Errorf("serverless compute currently requires resources.gpu_count 1")
	}
	if out.Endpoint == "" {
		out.Endpoint = out.Name
	}
	if err := support.V1().ValidateProvider(out.Runtime.Engine, out.Provider.Cloud, out.Compute.Mode, out.Provider.Adapter); err != nil {
		return out, fmt.Errorf("support policy: %w", err)
	}
	if err := support.V1().ValidateAccelerator(out.Runtime.Engine, out.Provider.Cloud, out.Compute.Mode, out.Provider.Adapter, out.Resources.GPU); err != nil {
		return out, fmt.Errorf("support policy: %w", err)
	}
	if pinnedImage {
		tuple := optimizationcapability.Tuple{Runtime: out.Runtime.Engine, RuntimeVersion: out.Runtime.Version, Model: out.Model.ID, Accelerator: out.Resources.GPU, GPUCount: out.Resources.GPUCount}
		if err := optimizationcapability.ValidateEngineArgsFor(tuple, out.Runtime.Args, out.Runtime.Env); err != nil {
			return out, err
		}
	} else if err := optimizationcapability.RefuseUnsafeEngineArgs(out.Runtime.Args); err != nil {
		return out, err
	}
	// A serverless worker runs the operator's template image and a Dynamo
	// serving graph the operator's Dynamo image, so only a pinned elastic image
	// must match the recorded release.
	if pinnedImage && out.Compute.Mode != "serverless" && out.Serving.Normalize().Empty() {
		if err := support.ValidateRuntimeVersion(out.Runtime.Engine, out.Runtime.Version, out.Resources.GPU); err != nil {
			return out, fmt.Errorf("support policy: %w", err)
		}
	}
	if out.Provider.Cloud == "aws" && out.Provider.Region == "" {
		return out, fmt.Errorf("AWS BYOC requires provider.region")
	}
	if out.Runtime.Engine == "custom-oci" && out.Runtime.Workload.Empty() {
		return out, fmt.Errorf("runtime.workload is required for custom-oci")
	}
	if !out.Runtime.Workload.Empty() {
		if err := out.Runtime.Workload.Validate(); err != nil {
			return out, fmt.Errorf("runtime.workload: %w", err)
		}
		if out.Compute.Mode != "elastic" {
			return out, fmt.Errorf("custom OCI workloads require compute.mode elastic")
		}
	}
	if err := support.ValidateRuntimeEnv(out.Runtime.Engine, out.Runtime.Version, out.Resources.GPU, out.Runtime.Workload, out.Runtime.Env); err != nil {
		return out, fmt.Errorf("runtime.env: %w", err)
	}
	if err := kerneltuning.ValidateForDeployment(out.Runtime.KernelConfigs, out.Runtime.Engine, out.Runtime.Version, out.Resources.GPU, out.Runtime.Workload.Empty()); err != nil {
		return out, fmt.Errorf("runtime.kernel_configs: %w", err)
	}
	if err := modelimport.ValidateDeployment(out.Model.ID, out.Model.Revision, out.Runtime.Engine, out.Compute.Mode, out.Model.Adapters, out.Runtime.Args); err != nil {
		return out, fmt.Errorf("model: %w", err)
	}
	if out.Scaling.MaxReplicas < out.Scaling.MinReplicas {
		return out, fmt.Errorf("scaling.max_replicas must be >= scaling.min_replicas")
	}
	if out.Compute.Mode == "serverless" && out.Scaling.MinReplicas != 0 {
		return out, fmt.Errorf("serverless compute requires scaling.min_replicas 0")
	}
	out.Serving = out.Serving.Normalize()
	if err := out.Serving.Validate(out.Runtime.Engine, out.Provider.Cloud, out.Provider.Adapter, out.Scaling.MinReplicas, out.Scaling.MaxReplicas); err != nil {
		return out, fmt.Errorf("serving: %w", err)
	}
	return out, nil
}
