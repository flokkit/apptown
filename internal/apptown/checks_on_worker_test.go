package apptown

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flokkit/apptown/internal/execfile"
	"github.com/flokkit/apptown/internal/ids"
	"github.com/flokkit/apptown/stock"

	"github.com/flokkit/apptown/internal/apptown/inference"
	"github.com/flokkit/apptown/internal/apptown/integration"
	"github.com/flokkit/apptown/internal/apptown/schema"
	"github.com/flokkit/apptown/internal/apptown/usage"
	"github.com/flokkit/apptown/internal/apptown/verification"
	"github.com/flokkit/apptown/internal/apptown/workflow"
	"github.com/flokkit/apptown/internal/deploy/docker/dockerfake"
	"github.com/flokkit/apptown/internal/execution"
	"github.com/flokkit/apptown/internal/execution/executionfake"
	"github.com/flokkit/apptown/internal/gitexec/gittest"
	"github.com/flokkit/apptown/internal/worker"
	"github.com/flokkit/apptown/internal/worker/workertest"
)

// workerCheckDocker is a worker's Docker for checks that answers as a real
// one would, enough for every check path: images (inspect, pull, build,
// save), and runs that write a clean SARIF report when a scanner asks. A
// run whose command says "exit 7" exits 7, as a failing test would, and a
// run given a mise configuration records it. A screenshot capture answers
// with two pictures of the home page and a named page that left the
// preview, or fails when a page is /shots-fail.
func workerCheckDocker(t *testing.T, calls string) string {
	t.Helper()
	dir := t.TempDir()
	have := filepath.Join(dir, "have")
	if err := os.MkdirAll(have, 0o755); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "docker")
	script := `#!/bin/sh
echo "worker $@" >> "` + calls + `"
[ "$1" = "--config" ] && shift 2
case "$*" in inspect*OOMKilled*) echo false; exit 0;; "rm -f "*) exit 0;; esac
case "$*" in
"buildx version") echo "github.com/docker/buildx v0.38.1"; exit 0;;
"context show") echo default; exit 0;;
"buildx inspect default") printf 'Name: default\nDriver: docker\n'; exit 0;;
esac
case "$1" in
image)
  [ "$2" = inspect ] || exit 0
  name=$(echo "$5" | tr '/:@' '___')
  [ -f "` + have + `/$name" ] || { echo "Error: No such image: $5" >&2; exit 1; }
  echo "\"sha256:$name\" {\"forge.go.version\":\"1.24.4\"}"; exit 0;;
pull) touch "` + have + `/$(echo "$2" | tr '/:@' '___')"; exit 0;;
build) tag=""; prev=""; for a in "$@"; do [ "$prev" = "-t" ] && tag="$a"; prev="$a"; done; touch "` + have + `/$(echo "$tag" | tr '/:@' '___')"; exit 0;;
save) exit 0;;
inspect) echo "running healthy"; exit 0;;
run)
  prev=""; work=""
  for arg in "$@"; do
    case "$arg" in *:/work|*:/work:ro) [ "$prev" = "-v" ] && work="${arg%%:/work*}";; esac
    case "$arg" in *:/etc/mise/config.toml:ro) [ "$prev" = "-v" ] && { cat "${arg%%:/etc/mise/config.toml:ro}"; echo END; } >> "` + calls + `";; esac
    prev="$arg"
  done
  for arg in "$@"; do
    case "$arg" in */shots-fail) echo "the browser crashed" >&2; exit 2;; esac
  done
  for arg in "$@"; do
    case "$arg" in /work/.apptown/*.sarif) mkdir -p "$work/.apptown"; echo '{"version":"2.1.0","runs":[]}' > "$work/${arg#/work/}";; esac
    case "$arg" in /work/.apptown/screenshots.json) mkdir -p "$work/.apptown"; printf '%s' '` + shotsAnswer + `' > "$work/.apptown/screenshots.json";; esac
  done
  for arg in "$@"; do
    case "$arg" in *"exit 7"*) exit 7;; esac
  done
  exit 0;;
esac
exit 0
`
	if err := execfile.Write(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binary
}

// onWorkerWithATripwire moves a's checks to an in-process worker and gives
// this machine a Docker that fails any command and records every call, as
// the calls file's "local" lines, beside the worker's. Container listings
// answer "none": taking a change asks who writes its folder, which is not a
// check. The worker's agent image is named from the repository's context.
func onWorkerWithATripwire(t *testing.T, a *App) (calls string) {
	t.Helper()
	calls = filepath.Join(t.TempDir(), "calls")
	ca := workertest.NewCA(t)
	srv := workertest.StartServer(t, ca, &worker.Server{ToolVersions: stock.Versions(), Installation: workertest.Installation, State: t.TempDir(),
		Checks: execution.Runner{DockerBinary: workerCheckDocker(t, calls)}})
	a.cfg.worker = &execution.WorkerTasks{URL: srv.URL, Client: workertest.Client(t, ca, workertest.Installation)}
	a.cfg.agentContext = "../../deploy/apptown-agent"
	localDockerTripwire(t, a, calls)
	recomposeChecks(t, a)
	return calls
}

// localDockerTripwire gives this machine a Docker, for its process runner
// and its Docker client, that fails any command and records every call as
// a "local" line in calls. Container listings answer "none": taking a
// change asks who writes its folder, which runs nothing.
func localDockerTripwire(t *testing.T, a *App, calls string) {
	t.Helper()
	local := filepath.Join(t.TempDir(), "local-docker")
	if err := execfile.Write(local, []byte("#!/bin/sh\necho \"local $@\" >> "+calls+"\nexit 99\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a.processRunner = execution.Runner{DockerBinary: local}
	refused := newDockerFake()
	refused.SetReply(func(args []string) ([]byte, error, bool) {
		f, _ := os.OpenFile(calls, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
		f.WriteString("local " + strings.Join(args, " ") + "\n")
		f.Close()
		if len(args) > 0 && args[0] == "ps" {
			return nil, nil, true
		}
		return nil, os.ErrPermission, true
	})
	a.docker.Client = refused
}

// recomposeChecks composes a's checks and Work from its configuration
// again, as a start with that configuration does.
func recomposeChecks(t *testing.T, a *App) {
	t.Helper()
	a.evaluator = verification.NewEffects(checksFor(a).Run, runtimeFor(a))
	a.scanners = scannersFor(a)
	a.scanSteps = scanStepsFor(a)
	a.verification = changesFor(a)
	a.guidance = guidanceFor(a)
	rebuildWork(t, a, func(*workflow.Dependencies) {})
}

// onlyTheWorker says every check ran on the worker: the calls it expects
// reached it, and this machine's Docker was asked nothing but who writes a
// change's folder.
func onlyTheWorker(t *testing.T, calls string, want ...string) {
	t.Helper()
	recorded, _ := os.ReadFile(calls)
	got := string(recorded)
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("the worker was not asked for %q:\n%s", w, got)
		}
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "local ") && !strings.HasPrefix(line, "local ps ") {
			t.Fatalf("a check touched this machine's Docker: %s\n%s", line, got)
		}
	}
}

// With a worker configured, no check runs on this machine.
// This machine's Docker fails any command; every check path goes to the
// worker: apptown check, a working run's guidance step, a landing's gates
// (guidance, a source scan, an image scan and the history scan), and the
// merge-only compile check through the shipping AppTown composes.
func TestNoCheckRunsOnThisMachineWhenAWorkerIsConfigured(t *testing.T) {
	t.Parallel()
	app := "app:\n  web:\n    build: .\n    ports: [\"8080\"]\n    public: true\n"
	t.Run("apptown check and a working run", func(t *testing.T) {
		t.Parallel()
		a, ch := step1ReviewGuidance(t, true, `[{"appliesTo": ["repository"], "name":"source","evaluator":"sh","sh":"true"},{"appliesTo": ["repository"], "name":"image","evaluator":"tool","tool":"self-check","severity":"high"}]`)
		attachScanner(t, a, "self-check", map[string]any{"command": []string{"python", "manage.py", "check"}, "target": "exec-image", "manual": true})
		attachScanner(t, a, "semgrep", map[string]any{"image": "semgrep:test", "command": []string{"semgrep", "--sarif", "--output", "/work/.apptown/semgrep.sarif", "/work"},
			"report": ".apptown/semgrep.sarif", "format": "sarif", "kind": "sast", "target": "source"})
		calls := onWorkerWithATripwire(t, a)
		ws := (workflow.Layout{DataDir: a.cfg.dataDir}).ChangeWorkspace(ch.ID)
		for name, body := range map[string]string{".apptown/app.yaml": app, "Dockerfile": "FROM scratch\n"} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(ws, name)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(ws, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		gittest.Run(t, ws, "add", "-f", ".")
		gittest.Run(t, ws, "-c", "user.name=t", "-c", "user.email=t@example.org", "commit", "-qm", "an app")
		if out, err := a.verification.Check(a.asEngine(context.Background()), ch, verification.Selection{}); err != nil || out["ok"] != true {
			t.Fatalf("apptown check on the worker: %v %v", out, err)
		}
		run := step1ReviewRun(t, a, ch)
		if step := reviewExecute(t, a, run, "guidance"); step.Status != workflow.StatusPass {
			t.Fatalf("the guidance step on the worker: %s %s", step.Status, step.Evidence)
		}
		onlyTheWorker(t, calls, "worker build --label apptown.built=1 --builder default --label apptown.class=check -t apptown-conform:", "--init --name apptown-check-", "python manage.py check", "semgrep --sarif")
	})
	t.Run("a landing's gates", func(t *testing.T) {
		t.Parallel()
		a := testApp(t)
		attachScanner(t, a, "self-check", map[string]any{"command": []string{"python", "manage.py", "check"}, "target": "exec-image", "manual": true})
		attachScanner(t, a, "semgrep", map[string]any{"image": "semgrep:test", "command": []string{"semgrep", "--sarif", "--output", "/work/.apptown/semgrep.sarif", "/work"},
			"report": ".apptown/semgrep.sarif", "format": "sarif", "kind": "sast", "target": "source"})
		attachScanner(t, a, "trivy", map[string]any{"image": "trivy:test", "command": []string{"image", "--input", "${IMAGE_TAR}", "--format", "sarif", "--output", "/work/.apptown/trivy.sarif"},
			"report": ".apptown/trivy.sarif", "format": "sarif", "kind": "vuln", "target": "image"})
		attachScanner(t, a, "secrets", map[string]any{"image": "gitleaks:test", "command": []string{"detect", "--source", "/work", "--report-path", "/work/.apptown/secrets.sarif"},
			"historyCommand": []string{"git", "/history", "--log-opts", "${HISTORY_RANGE}", "--report-path", "/work/.apptown/secrets.sarif"},
			"report":         ".apptown/secrets.sarif", "format": "sarif", "kind": "secret", "target": "source"})
		calls := onWorkerWithATripwire(t, a)
		run, _ := reviewLanding(t, a, []schema.Step{
			{Name: "guidance", Uses: "guidance/conformance"},
			{Name: "source", Uses: "scan", With: map[string]any{"scanner": "semgrep"}},
			{Name: "image", Uses: "scan", With: map[string]any{"scanner": "trivy"}},
			{Name: "history", Uses: "scan", With: map[string]any{"scanner": "secrets"}},
		}, map[string]string{".apptown/app.yaml": app, "Dockerfile": "FROM scratch\n"}, func(pid ids.ID) {
			adopt(t, a, pid, "worker-gates", 1, `[{"appliesTo": ["repository"], "name":"source","evaluator":"sh","sh":"true"},{"appliesTo": ["repository"], "name":"image","evaluator":"tool","tool":"self-check","severity":"high"}]`)
		})
		for _, name := range []string{"guidance", "source", "image", "history"} {
			if step := reviewExecute(t, a, run, name); step.Status != workflow.StatusPass {
				t.Fatalf("the landing's %s gate on the worker: %s %s", name, step.Status, step.Evidence)
			}
		}
		onlyTheWorker(t, calls, "python manage.py check", "semgrep --sarif", "worker save sha256:", "image --input /work/.apptown/image.tar", "git /history --log-opts")
	})
	t.Run("the merge-only compile check", func(t *testing.T) {
		t.Parallel()
		a := testApp(t)
		calls := onWorkerWithATripwire(t, a)
		run, _ := reviewLanding(t, a, []schema.Step{{Name: "build", Uses: "build"}}, map[string]string{"go.mod": "module example\n"}, nil)
		// A merge-only release compiles main as merged: the landing's work is
		// put on main here (raw Git: the test has no merge to run).
		repo := a.projectRepoPath("review-landing")
		if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, repo, "add", "go.mod")
		gittest.Run(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.org", "commit", "-qm", "merged")
		step := reviewExecute(t, a, run, "build")
		if step.Status != workflow.StatusPass {
			t.Fatalf("the merge-only release on the worker: %s %s", step.Status, step.Evidence)
		}
		if !strings.Contains(string(step.Evidence), `"cleanTreeBuild":"pass"`) {
			t.Fatalf("the merge-only release did not compile its tree: %s", step.Evidence)
		}
		image, err := worker.AgentImage(a.cfg.agentContext)
		if err != nil {
			t.Fatal(err)
		}
		onlyTheWorker(t, calls, "--init --name apptown-check-", image+" sh -c", "go build ./...")
	})
}

func placementOf(t *testing.T, s *workflow.Step) *workflow.Placement {
	t.Helper()
	var ev struct{ Placement *workflow.Placement }
	if err := json.Unmarshal(s.Evidence, &ev); err != nil {
		t.Fatal(err)
	}
	return ev.Placement
}

func readStep(t *testing.T, a *App, id ids.ID) *workflow.Step {
	t.Helper()
	s, err := workflow.ReadStepIn(context.Background(), a.DB, id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// With a worker, checks run there and a passing tests gate lands: its result
// records the worker it ran on.
func TestWithAWorkerAPassingGateLands(t *testing.T) {
	t.Parallel()
	a := testApp(t)
	calls := onWorkerWithATripwire(t, a)
	run, source := reviewLanding(t, a, []schema.Step{{Name: "tests", Uses: "tests"}}, map[string]string{
		"go.mod":            "module example\n",
		".apptown/app.yaml": "version: 2\napp:\n  web:\n    build: .\n    public: true\n    ports: [\"8080\"]\n    tools: [go]\n    test: [\"go test -json ./...\"]\n",
	}, nil)
	step := reviewExecute(t, a, run, "tests")
	if p := placementOf(t, step); step.Status != workflow.StatusPass || p == nil || *p != (workflow.Placement{Worker: a.cfg.worker.URL}) {
		t.Fatalf("the tests gate on the worker: %s %s", step.Status, step.Evidence)
	}
	onlyTheWorker(t, calls, "go test -json ./...")
	if obs, err := mergeEffectForTest(t, a, source); err != nil || !obs.Merged {
		t.Fatalf("a passing gate on the worker did not land: %+v %v", obs, err)
	}
}

func newDockerFake() *dockerfake.Daemon {
	return dockerfake.New()
}

// A real isolated CheckJudge's typed block must reach Guidance's settlement,
// rather than becoming an unjudged-check string. The same step passes after
// the owner records recovery; no task or provider call starts while failed.
func TestChecksBindingBlockSurvivesTheGuidanceStepAndResumes(t *testing.T) {
	t.Parallel()
	a, ch := step1ReviewGuidance(t, true, `[{"appliesTo":["repository"],"name":"inspect-source","evaluator":"llm","scope":"tree","rubric":"Inspect the source","expects":"The source exists","files":["README.md"]}]`)
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		fmt.Fprint(w, `{"model":"model","choices":[{"message":{"content":"checked"}}],"usage":{"prompt_tokens":10,"completion_tokens":1,"cost":0.001}}`)
	}))
	defer provider.Close()
	raw, _ := json.Marshal(map[string]any{"baseUrl": provider.URL, "models": []string{"model"}, "providerDef": map[string]any{"apiKey": "fixture"}})
	if _, err := a.Integrations.Bindings.Upsert(t.Context(), "checks", integration.CapModel, "checks", string(raw), false); err != nil {
		t.Fatal(err)
	}
	if err := a.Models.Set(t.Context(), "checks", "", "checks/model", "fixture"); err != nil {
		t.Fatal(err)
	}
	gateway := inference.New([]netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, inference.Identity{Checks: &a.checkSessions}, a.providers, usage.NewRequests(a.DB))
	driver := &recoveryCheckTask{gateway: gateway}
	j := &verification.CheckJudge{Driver: driver, Image: func(context.Context) (string, error) { return "fixture-agent@immutable", nil }, Models: recoveryCheckModels{}, Sessions: &a.checkSessions, Capacity: a.capacity, Directory: t.TempDir(), Profile: "fixture", TimeLimit: time.Minute, TokenLimit: 10000}
	a.checkJudge = j
	recomposeChecks(t, a)
	a.Integrations.OnRecovery(resourceRecoveryFor(a).Resume)
	b, err := a.Integrations.Bindings.ByName(t.Context(), "checks")
	if err != nil {
		t.Fatal(err)
	}
	if err = a.Integrations.MarkFailed(t.Context(), b.ID, b.Version, "out of credit", "model"); err != nil {
		t.Fatal(err)
	}
	run := step1ReviewRun(t, a, ch)
	step := reviewExecute(t, a, run, "guidance")
	if step.Status != workflow.StatusError || !strings.Contains(string(step.Evidence), "blockedOn") || driver.starts.Load() != 0 || calls.Load() != 0 {
		t.Fatalf("check started or lost block: %s %s starts=%d calls=%d", step.Status, step.Evidence, driver.starts.Load(), calls.Load())
	}
	snapshot, err := a.Work.Snapshot(a.asEngine(t.Context()), run.ID, workflow.DetailView)
	if err != nil || snapshot.WaitingOn.Kind != "resource" || snapshot.WaitingOn.Tone != "warn" {
		t.Fatalf("waiting: %+v %v", snapshot, err)
	}
	// Repair settings, then use the same saved model check as Test connection.
	raw, _ = json.Marshal(map[string]any{"baseUrl": provider.URL, "models": []string{"model"}, "model": "checks/model", "providerDef": map[string]any{"apiKey": "fixture"}})
	if _, err = a.Integrations.Bindings.Upsert(t.Context(), "checks", integration.CapModel, "checks", string(raw), false); err != nil {
		t.Fatal(err)
	}
	if h, err := a.Integrations.TestSaved(t.Context(), "checks", connectorHealthFor(a)); err != nil || !h.OK {
		t.Fatalf("connection: %+v %v", h, err)
	}
	if err = a.Work.ExecuteStep(a.asEngine(t.Context()), step.ID); err != nil {
		t.Fatal(err)
	}
	got, err := workflow.ReadStepIn(t.Context(), a.DB, step.ID)
	if err != nil || got.Status != workflow.StatusPass || driver.starts.Load() != 1 || calls.Load() != 1 {
		t.Fatalf("recovered check: %+v %v starts=%d calls=%d", got, err, driver.starts.Load(), calls.Load())
	}
}

type recoveryCheckModels struct{}

func (recoveryCheckModels) ModelsJSON(context.Context) ([]byte, error) {
	return []byte(`{"providers":{}}`), nil
}

type recoveryCheckTask struct {
	executionfake.Tasks
	gateway *inference.Gateway
	starts  atomic.Int32
	spec    execution.TaskSpec
}

func (d *recoveryCheckTask) Ensure(ctx context.Context, s execution.TaskSpec) (execution.TaskObservation, error) {
	d.spec = s
	return d.Tasks.Ensure(ctx, s)
}
func (d *recoveryCheckTask) Start(ctx context.Context, ref execution.TaskRef) error {
	d.starts.Add(1)
	s := d.spec
	token := ""
	for _, e := range s.Env {
		if strings.HasPrefix(e, "APPTOWN_SESSION_TOKEN=") {
			token = strings.TrimPrefix(e, "APPTOWN_SESSION_TOKEN=")
		}
	}
	request := httptest.NewRequest("POST", "/providers/checks/chat/completions", strings.NewReader(`{"model":"model","messages":[{"role":"user","content":"inspect"}]}`))
	request.RemoteAddr = "192.0.2.10:12"
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	d.gateway.ServeHTTP(response, request)
	if response.Code != 200 {
		return fmt.Errorf("test gateway returned %d", response.Code)
	}
	dir := filepath.Join(s.Workspace, ".apptown")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "check.json"), []byte(`{"verdict":"pass","evidence":"/src/README.md:1","note":"source checked"}`), 0600); err != nil {
		return err
	}
	for _, f := range s.Files {
		if f.Path == "/apptown/config/session.jsonl" {
			if err := os.WriteFile(filepath.Join(dir, "session.jsonl"), f.Content, 0600); err != nil {
				return err
			}
		}
	}
	return d.Tasks.Start(ctx, ref)
}
