package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
)

var ErrUnavailable = errors.New("router unavailable")

type Spec struct {
	DeploymentID, ProcessID, Model string
	Workers                        []string
	Strategy, Host                 string
	Port                           int
	// WorkerAPIKey authenticates the router to the selected worker set. It is
	// deployment-scoped for BYOC replicas and must not be replaced by the
	// control-plane API key.
	WorkerAPIKey string
}
type Backend interface {
	Start(context.Context, Spec) (string, error)
	Stop(string) error
	Running(string) bool
}

type VLLM struct {
	Binary, APIKey string
	// ReadinessTimeout bounds how long Start waits for a new router to serve.
	// Zero means defaultReadinessTimeout.
	ReadinessTimeout time.Duration
	mu               sync.Mutex
	processes        map[string]*process
}

const (
	defaultReadinessTimeout = 10 * time.Second
	// readinessRequestTimeout bounds one readiness request. A model list is
	// answered by the engine's API server without a generation slot, so this
	// can stay short while every running request still streams.
	readinessRequestTimeout = 2 * time.Second
)

type process struct {
	cmd  *exec.Cmd
	done chan error
}

func NewVLLM(binary, apiKey string) *VLLM {
	return &VLLM{Binary: binary, APIKey: apiKey, processes: make(map[string]*process)}
}

func (v *VLLM) Command(binary string, s Spec) []string {
	args := []string{binary, "--host", s.Host, "--port", strconv.Itoa(s.Port), "--policy", domain.RoutingStrategies[s.Strategy], "--worker-urls"}
	args = append(args, s.Workers...)
	// vLLM Router otherwise binds every process to metrics port 29000. Give each
	// generation a deterministic companion port so the candidate and retiring
	// generations can overlap safely during publication.
	metricsPort := s.Port + 30000
	if metricsPort > 65535 {
		metricsPort = s.Port - 10000
	}
	workerAPIKey := s.WorkerAPIKey
	if workerAPIKey == "" {
		workerAPIKey = v.APIKey
	}
	// vLLM Router checks new workers every 30 seconds by default, while the
	// control plane has a bounded startup deadline. A one-second check keeps the
	// router honest without turning a healthy worker into a repeated timeout.
	return append(args, "--api-key", workerAPIKey, "--worker-startup-check-interval", "1", "--retry-max-retries", "1", "--prometheus-port", strconv.Itoa(metricsPort))
}
func (v *VLLM) Start(ctx context.Context, s Spec) (string, error) {
	processID := s.ProcessID
	if processID == "" {
		processID = s.DeploymentID
	}
	if v.Running(processID) {
		return "", fmt.Errorf("%w: process %s is already running", ErrUnavailable, processID)
	}
	binary, err := exec.LookPath(v.Binary)
	if err != nil {
		return "", fmt.Errorf("%w: %q is not installed", ErrUnavailable, v.Binary)
	}
	var stderr bytes.Buffer
	cmd := exec.Command(v.Command(binary, s)[0], v.Command(binary, s)[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = io.MultiWriter(os.Stderr, &stderr)
	if err = cmd.Start(); err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	running := &process{cmd: cmd, done: make(chan error, 1)}
	go func() { running.done <- cmd.Wait() }()
	v.mu.Lock()
	v.processes[processID] = running
	v.mu.Unlock()
	endpoint := fmt.Sprintf("http://%s:%d", s.Host, s.Port)
	workerAPIKey := s.WorkerAPIKey
	if workerAPIKey == "" {
		workerAPIKey = v.APIKey
	}
	timeout := v.ReadinessTimeout
	if timeout <= 0 {
		timeout = defaultReadinessTimeout
	}
	readyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := http.Client{Timeout: readinessRequestTimeout}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-readyCtx.Done():
			_ = v.Stop(processID)
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", fmt.Errorf("%w: readiness timeout", ErrUnavailable)
		case <-ticker.C:
			select {
			case <-running.done:
				v.mu.Lock()
				if v.processes[processID] == running {
					delete(v.processes, processID)
				}
				v.mu.Unlock()
				return "", fmt.Errorf("%w: exited during startup: %s", ErrUnavailable, stderr.String())
			default:
			}
			if servesModel(readyCtx, &client, endpoint, workerAPIKey, s.Model) {
				return endpoint, nil
			}
		}
	}
}

// servesModel reports whether a started vLLM Router can reach a worker that
// serves model with the worker key. The router binds its port only after a
// worker answered its health check, and it forwards a model list request with
// the caller's Authorization header to a worker. A model list waits for no
// generation slot, so it is answered while the worker runs a full batch;
// readiness by a one-token completion was not, and a route withdrawn under
// load could not come back until the load fell.
func servesModel(ctx context.Context, client *http.Client, endpoint, workerAPIKey, model string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/v1/models", nil)
	if err != nil {
		return false
	}
	if workerAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+workerAPIKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return false
	}
	var listed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&listed); err != nil {
		return false
	}
	if model == "" {
		return len(listed.Data) > 0
	}
	for _, entry := range listed.Data {
		if entry.ID == model {
			return true
		}
	}
	return false
}

func (v *VLLM) Stop(id string) error {
	v.mu.Lock()
	running := v.processes[id]
	delete(v.processes, id)
	v.mu.Unlock()
	if running == nil || running.cmd.Process == nil {
		return nil
	}
	_ = running.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-running.done:
		return nil
	case <-time.After(5 * time.Second):
		_ = running.cmd.Process.Kill()
		<-running.done
		return nil
	}
}
func (v *VLLM) Running(id string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	running := v.processes[id]
	if running == nil || running.cmd.Process == nil {
		return false
	}
	select {
	case <-running.done:
		delete(v.processes, id)
		return false
	default:
		return true
	}
}
