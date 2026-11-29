package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/specswitch"
)

// TestMain lets the test binary stand in for a vLLM engine when the command
// under test starts it with SPECSWITCH_FAKE_ENGINE=1.
func TestMain(m *testing.M) {
	if os.Getenv("SPECSWITCH_FAKE_ENGINE") == "1" {
		os.Exit(fakeEngine(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeEngine serves the routes the switch uses, like vLLM with sleep mode,
// and refuses inference while asleep.
func fakeEngine(args []string) int {
	flags := flag.NewFlagSet("fake", flag.ContinueOnError)
	host := flags.String("host", "", "")
	port := flags.String("port", "", "")
	name := flags.String("name", "", "")
	share := flags.String("gpu-memory-utilization", "", "")
	_ = flags.Bool("enable-sleep-mode", false, "")
	if flags.Parse(args) != nil || os.Getenv("VLLM_SERVER_DEV_MODE") != "1" {
		fmt.Println("fake engine: needs --host, --port and VLLM_SERVER_DEV_MODE=1")
		return 2
	}
	var mu sync.Mutex
	asleep := false
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"fake/model"}]}`)
	})
	mux.HandleFunc("POST /v1/completions", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if asleep {
			http.Error(w, "asleep", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintf(w, `{"engine":%q,"share":%q}`, *name, *share)
	})
	mux.HandleFunc("POST /sleep", func(http.ResponseWriter, *http.Request) { mu.Lock(); asleep = true; mu.Unlock() })
	mux.HandleFunc("POST /wake_up", func(http.ResponseWriter, *http.Request) { mu.Lock(); asleep = false; mu.Unlock() })
	mux.HandleFunc("GET /is_sleeping", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(w, `{"is_sleeping":%t}`, asleep)
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, "vllm:num_requests_running 0\n") })
	fmt.Println("fake engine listening")
	if err := http.ListenAndServe(net.JoinHostPort(*host, *port), mux); err != nil {
		fmt.Println(err)
		return 1
	}
	return 0
}

// freePorts returns n different loopback ports for the engines, free a moment
// ago. It keeps all n open until it has them all: on Linux a listener on port
// 0 gets one of about 7,000 ports (the odd ones in the lower half of the
// ephemeral range), so ports taken and let go one at a time can repeat. On 29
// November CI gave the switch's address and drafts-3's the same port, and the
// test talked to drafts-3 without the switch. The switch itself listens on port
// 0 (startCommand).
func freePorts(t *testing.T, n int) []string {
	t.Helper()
	ports := make([]string, n)
	listeners := make([]net.Listener, 0, n)
	defer func() {
		for _, listener := range listeners {
			listener.Close()
		}
	}()
	for index := range ports {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners = append(listeners, listener)
		_, ports[index], _ = net.SplitHostPort(listener.Addr().String())
	}
	return ports
}

func engineFor(t *testing.T, name string, drafts int, port string) specswitch.Engine {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return specswitch.Engine{Name: name, Drafts: drafts, URL: "http://127.0.0.1:" + port, Room: 4,
		Command: []string{executable, "--host", "127.0.0.1", "--port", port, "--name", name, "--enable-sleep-mode"},
		Env:     map[string]string{"SPECSWITCH_FAKE_ENGINE": "1"}}
}

func TestCheckEngineCommandKeepsEnginesOnTheLoopback(t *testing.T) {
	good := specswitch.Engine{Name: "drafts-3", URL: "http://127.0.0.1:8101",
		Command: []string{"vllm", "serve", "/weights/m", "--host", "127.0.0.1", "--port", "8101", "--enable-sleep-mode"}}
	if err := checkEngineCommand(good); err != nil {
		t.Fatalf("good command refused: %v", err)
	}
	cases := map[string][]string{
		"no host":       {"vllm", "serve", "m", "--port", "8101", "--enable-sleep-mode"},
		"every address": {"vllm", "serve", "m", "--host", "0.0.0.0", "--port", "8101", "--enable-sleep-mode"},
		"other port":    {"vllm", "serve", "m", "--host", "127.0.0.1", "--port=8102", "--enable-sleep-mode"},
		"no sleep mode": {"vllm", "serve", "m", "--host", "127.0.0.1", "--port", "8101"},
	}
	for name, command := range cases {
		engine := good
		engine.Command = command
		if err := checkEngineCommand(engine); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCommandStartsEnginesSleepsAllButOneAndServes(t *testing.T) {
	ports := freePorts(t, 2)
	three, one := engineFor(t, "drafts-3", 3, ports[0]), engineFor(t, "drafts-1", 1, ports[1])
	served, out, stop := startCommand(t, specswitch.Config{Listen: "127.0.0.1:0", AdminListen: "127.0.0.1:0",
		Engines:  []specswitch.Engine{three, one},
		Policies: map[string][]specswitch.Band{"throughput": {{UpTo: 8, Engine: "drafts-3"}, {Engine: "drafts-1"}}}, Policy: "throughput"})

	// The switch answers /health itself, with the engine it keeps awake.
	health, err := http.Get("http://" + served.Listen + "/health")
	if err != nil {
		t.Fatal(err)
	}
	var switchHealth struct {
		Healthy bool   `json:"healthy"`
		Awake   string `json:"awake"`
	}
	_ = json.NewDecoder(health.Body).Decode(&switchHealth)
	health.Body.Close()
	if health.StatusCode != http.StatusOK || !switchHealth.Healthy || switchHealth.Awake != "drafts-3" {
		t.Fatalf("/health answered %d %+v, want the switch healthy with drafts-3 awake", health.StatusCode, switchHealth)
	}
	response, err := http.Post("http://"+served.Listen+"/v1/completions", "application/json", strings.NewReader(`{"model":"fake/model","prompt":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), `"drafts-3"`) {
		t.Fatalf("got %d %s, want an answer from drafts-3", response.StatusCode, body)
	}
	sleeping := func(engine specswitch.Engine) bool {
		response, err := http.Get(engine.URL + "/is_sleeping")
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var state struct {
			IsSleeping bool `json:"is_sleeping"`
		}
		_ = json.NewDecoder(response.Body).Decode(&state)
		return state.IsSleeping
	}
	if sleeping(three) || !sleeping(one) {
		t.Fatalf("drafts-3 asleep=%t, drafts-1 asleep=%t; want only drafts-1 asleep", sleeping(three), sleeping(one))
	}
	state, err := http.Get("http://" + served.Admin + "/switch/state")
	if err != nil {
		t.Fatal(err)
	}
	state.Body.Close()
	if state.StatusCode != http.StatusOK {
		t.Fatalf("admin state answered %d", state.StatusCode)
	}
	if err := stop(); err != nil {
		t.Fatalf("run ended with %v", err)
	}
	if _, err := http.Get(three.URL + "/health"); err == nil {
		t.Fatal("an engine still answers after the command stopped")
	}
	if !strings.Contains(out.String(), "[drafts-1] fake engine listening") {
		t.Fatalf("engine output was not passed on with its name:\n%s", out.String())
	}
}

func TestCommandExitsWhenAnEngineCannotStart(t *testing.T) {
	ports := freePorts(t, 2)
	three, one := engineFor(t, "drafts-3", 3, ports[0]), engineFor(t, "drafts-1", 1, ports[1])
	one.Env = nil // the test binary then runs its tests instead of serving, and exits
	one.Command = []string{"/usr/bin/false", "--host", "127.0.0.1", "--port", ports[1], "--enable-sleep-mode"}
	cfg := specswitch.Config{Listen: "127.0.0.1:0", Engines: []specswitch.Engine{three, one},
		Policies: map[string][]specswitch.Band{"throughput": {{UpTo: 8, Engine: "drafts-3"}, {Engine: "drafts-1"}}}, Policy: "throughput"}
	encoded, _ := json.Marshal(cfg)
	var out lockedBuffer
	err := run(context.Background(), []string{"--config-json", string(encoded), "--start-timeout", "20s"}, &out)
	if err == nil || !strings.Contains(err.Error(), "drafts-1") {
		t.Fatalf("run returned %v, want a failure naming drafts-1", err)
	}
}

// startCommand runs the command with cfg until stop is called or the test
// ends. It returns once the command logs that it serves, with the addresses
// that line names. stop ends the command and returns what run returned.
func startCommand(t *testing.T, cfg specswitch.Config) (served servingLine, out *lockedBuffer, stop func() error) {
	t.Helper()
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	out = &lockedBuffer{serving: make(chan servingLine, 1)}
	var runErr error
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		runErr = run(ctx, []string{"--config-json", string(encoded), "--start-timeout", "30s"}, out)
	}()
	stop = func() error {
		cancel()
		<-ended
		return runErr
	}
	t.Cleanup(func() { _ = stop() })
	select {
	case served = <-out.serving:
	case <-ended:
		t.Fatalf("the command ended before it served: %v\n%s", runErr, out.String())
	case <-time.After(time.Minute):
		t.Fatalf("the command did not serve within a minute:\n%s", out.String())
	}
	return served, out, stop
}

// servingLine is the log record in which the command says it serves.
type servingLine struct {
	Msg    string `json:"msg"`
	Listen string `json:"listen"`
	Admin  string `json:"admin"`
}

// lockedBuffer keeps the command's output and passes the serving line on to
// serving, when that is set.
type lockedBuffer struct {
	mu      sync.Mutex
	b       bytes.Buffer
	serving chan servingLine
}

// Write takes whole lines: the command writes each log record, and each line
// of an engine's output, with one call.
func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var line servingLine
	if l.serving != nil && json.Unmarshal(p, &line) == nil && line.Msg == "speculation switch serving" {
		select {
		case l.serving <- line:
		default:
		}
	}
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestCommandSizesEnginesFromWhatTheFirstKeepsAsleep(t *testing.T) {
	ports := freePorts(t, 3)
	three, one, none := engineFor(t, "drafts-3", 3, ports[0]), engineFor(t, "drafts-1", 1, ports[1]), engineFor(t, "drafts-0", 0, ports[2])
	three.Command = append(three.Command, "--gpu-memory-utilization", specswitch.MemoryShareToken)
	one.Command = append(one.Command, "--gpu-memory-utilization", specswitch.MemoryShareToken)
	none.Command = append(none.Command, "--gpu-memory-utilization", "0.80")
	served, out, stop := startCommand(t, specswitch.Config{Listen: "127.0.0.1:0", Engines: []specswitch.Engine{three, one, none},
		Policies: map[string][]specswitch.Band{"throughput": {{UpTo: 8, Engine: "drafts-3"}, {Engine: "drafts-1"}}}, Policy: "throughput",
		// One engine asleep keeps 900 MiB of an 81,559 MiB GPU.
		Memory: specswitch.Memory{Probe: []string{"/bin/sh", "-c", "echo '900, 81559'"}, MarginMiB: 512, MaxShare: 0.98}})
	defer func() {
		if err := stop(); err != nil {
			t.Errorf("run ended with %v", err)
		}
	}()
	response, err := http.Post("http://"+served.Listen+"/v1/completions", "application/json", strings.NewReader(`{"model":"fake/model","prompt":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if !strings.Contains(string(body), `"engine":"drafts-3","share":"0.971"`) {
		t.Fatalf("drafts-3 did not start with the measured share: %s\n%s", body, out.String())
	}
	if !strings.Contains(out.String(), `"msg":"memory share"`) || !strings.Contains(out.String(), `"share":0.971`) {
		t.Fatalf("the share was not logged:\n%s", out.String())
	}
}
