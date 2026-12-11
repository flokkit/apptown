package workflowexec

import (
	"time"

	"github.com/flokkit/apptown/internal/apptown/dependency"
	"github.com/flokkit/apptown/internal/apptown/imagelines"
	"github.com/flokkit/apptown/internal/apptown/model"
	"github.com/flokkit/apptown/internal/apptown/repositoryedit"
	"github.com/flokkit/apptown/internal/apptown/scm"
	"github.com/flokkit/apptown/internal/clock"
	"github.com/flokkit/apptown/internal/database"
	"github.com/flokkit/apptown/internal/deploy/docker"
	"github.com/flokkit/apptown/internal/execution"
	"github.com/flokkit/apptown/internal/progress"
)

const ScriptKind = "script"
const TestsKind = "tests"

// commands executes script and test steps. It shares Workflow's execution
// contract with agent work but requires no model, identity or harness service.
type commands struct {
	scopeLimit time.Duration // feedback budget excluding model slot waits; zero is 60 seconds
	capacity   *model.Scheduler
	images     imagelines.Resolver
	judge      updateJudge
	majors     majorDecider
	bounds     updateBounds
	fixes      fixDeclarations
	db         *database.DB
	cfg        CommandConfig
	runner     execution.Runner
	progress   *progress.Feeds
	publisher  repositoryedit.Publisher
	branches   *scm.Branches
	tasks      *TaskRunner
	panics     interface{ Panic(string, any, []byte) }
	docker     *docker.Scope
	checks     CompileCheck
	catalog    *dependency.Catalog
	clock      func() time.Time // AppTown's clock; nil is the real one
}

// now reads AppTown's clock.
func (a *commands) now() time.Time { return clock.Or(a.clock)() }

type CommandConfig struct {
	DataDir, Image string
	AppTownVersion string
}
type CommandDependencies struct {
	Capacity *model.Scheduler
	Images   imagelines.Resolver
	Judge    updateJudge
	// Majors decides direct dependency major moves at the aggressive level.
	Majors    majorDecider
	Bounds    updateBounds
	Fixes     fixDeclarations
	Runner    execution.Runner
	Progress  *progress.Feeds
	Publisher repositoryedit.Publisher
	Branches  *scm.Branches
	// Tasks runs Docker script steps as recorded tasks. Nil keeps the
	// unrecorded path (a runner that dies with AppTown).
	Tasks  *TaskRunner
	Panics interface{ Panic(string, any, []byte) }
	// Docker is asked which containers still write a script's folder.
	Docker *docker.Scope
	// Checks runs a tests step's command, on AppTown's check executor:
	// the worker when one is configured, else this machine. Its zero value
	// runs them through Runner, here.
	Checks CompileCheck
	// Catalog fulfils the app's declared needs (.apptown/app.yaml) as the
	// services a tests step's command runs beside.
	Catalog *dependency.Catalog
	// Now is AppTown's clock; nil is the real one.
	Now func() time.Time
}

func NewCommands(db *database.DB, deps CommandDependencies, cfg CommandConfig) *commands {
	if cfg.AppTownVersion == "" {
		cfg.AppTownVersion = "unknown"
	}
	c := &commands{capacity: deps.Capacity, images: deps.Images, db: db, judge: deps.Judge, majors: deps.Majors, fixes: deps.Fixes, bounds: deps.Bounds, cfg: cfg, runner: deps.Runner, progress: deps.Progress, publisher: deps.Publisher, branches: deps.Branches, tasks: deps.Tasks, panics: deps.Panics, docker: deps.Docker, checks: deps.Checks, catalog: deps.Catalog, clock: deps.Now}
	if deps.Tasks != nil {
		deps.Tasks.commands = c
		deps.Tasks.capacity = deps.Capacity
	}
	return c
}
