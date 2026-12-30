package module_manager_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"

	"github.com/deckhouse/deckhouse/pkg/log"
	metricsstorage "github.com/deckhouse/deckhouse/pkg/metrics-storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flant/addon-operator/pkg"
	mockhelm "github.com/flant/addon-operator/pkg/helm/test/mock"
	mockhelmres "github.com/flant/addon-operator/pkg/helm_resources_manager/test/mock"
	"github.com/flant/addon-operator/pkg/module_manager"
	"github.com/flant/addon-operator/pkg/module_manager/models/hooks"
	"github.com/flant/addon-operator/pkg/module_manager/models/modules"
	taskmeta "github.com/flant/addon-operator/pkg/task"
	modulerun "github.com/flant/addon-operator/pkg/task/tasks/module-run"
	"github.com/flant/addon-operator/pkg/utils"
	shtask "github.com/flant/shell-operator/pkg/task"
	"github.com/flant/shell-operator/pkg/task/queue"
)

type revisionClient struct {
	mockhelm.Client
	resume       chan struct{}
	firstReadErr error
	queues       []string
	reads        []int
	upgrades     []string
}

func (c *revisionClient) WithLogLabels(labels map[string]string) {
	c.queues = append(c.queues, labels[pkg.LogKeyQueue])
}

func (c *revisionClient) LastReleaseStatus(string) (string, string, error) {
	revision := len(c.upgrades)
	c.reads = append(c.reads, revision)
	if len(c.reads) == 1 {
		<-c.resume
		if c.firstReadErr != nil {
			return "", "", c.firstReadErr
		}
	}
	return strconv.Itoa(revision), "deployed", nil
}

func (c *revisionClient) UpgradeRelease(_, _ string, paths, _ []string, _ map[string]string, _ string) error {
	values, err := os.ReadFile(paths[0])
	if err != nil {
		return err
	}
	c.upgrades = append(c.upgrades, string(values))
	return nil
}

func newModuleForRun(t *testing.T, name string) *modules.BasicModule {
	t.Helper()
	mod, err := modules.NewBasicModule(name, t.TempDir(), 1, utils.Values{}, nil, nil)
	require.NoError(t, err)
	mod.WithDependencies(&hooks.HookExecutionDependencyContainer{GlobalValuesGetter: executionValues{}})
	mod.SetPhase(modules.CanRunHelm)
	return mod
}

func newHelmRunManager(t *testing.T, mod *modules.BasicModule, others ...*modules.BasicModule) (*module_manager.ModuleManager, *revisionClient) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(mod.Path, "Chart.yaml"), nil, 0o600))
	client := &revisionClient{resume: make(chan struct{})}
	mm := module_manager.NewModuleManagerForExecutionTest(t, t.Context(), mod, module_manager.ModuleManagerDependencies{
		MetricStorage:        metricsstorage.NewMetricStorage(metricsstorage.WithNewRegistry()),
		HelmResourcesManager: &mockhelmres.MockHelmResourcesManager{},
		Helm:                 mockhelm.NewClientFactory(client),
	}, others...)
	return mm, client
}

func startModuleRun(ctx context.Context, mm *module_manager.ModuleManager, name, queueName string) <-chan queue.TaskResult {
	task := shtask.NewTask(taskmeta.ModuleRun).WithQueueName(queueName).WithMetadata(taskmeta.HookMetadata{ModuleName: name})
	run := modulerun.NewTask(task, queueName != "main", mm, mm.GetDependencies().MetricStorage, nil, log.NewNop())
	done := make(chan queue.TaskResult, 1)
	go func() { done <- run.Handle(ctx) }()
	return done
}

func TestModuleRunSerializesHelmAcrossQueues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mod := newModuleForRun(t, "example")
		other := newModuleForRun(t, "other")
		mm, client := newHelmRunManager(t, mod, other)
		mod.SaveConfigValues(utils.Values{"message": "initial"})

		startup := startModuleRun(t.Context(), mm, mod.Name, "parallel_queue_0")
		synctest.Wait()
		require.Equal(t, []int{0}, client.reads)
		mod.SaveConfigValues(utils.Values{"message": "updated"})
		update := startModuleRun(t.Context(), mm, mod.Name, "main")
		synctest.Wait()
		assert.Equal(t, []int{0}, client.reads, "the update must wait before reading the revision")
		assert.Empty(t, update, "the pending update must not be discarded")

		independent := startModuleRun(t.Context(), mm, other.Name, "parallel_queue_1")
		assert.Equal(t, queue.Success, waitExecutionResult(t, independent).Status)
		assert.Equal(t, modules.Ready, other.GetPhase())

		close(client.resume)
		require.Equal(t, queue.Success, waitExecutionResult(t, startup).Status)
		require.Equal(t, queue.Success, waitExecutionResult(t, update).Status)
		require.Equal(t, []string{"parallel_queue_0", "main"}, client.queues)
		require.Equal(t, []int{0, 1}, client.reads)
		require.Len(t, client.upgrades, 2)
		require.Contains(t, client.upgrades[0], "message: initial")
		require.Contains(t, client.upgrades[1], "message: updated")
		require.Equal(t, modules.Ready, mod.GetPhase())
	})
}

func TestModuleRunCanceledWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mod := newModuleForRun(t, "example")
		mm, client := newHelmRunManager(t, mod)
		running := startModuleRun(t.Context(), mm, mod.Name, "main")
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		waiting := startModuleRun(ctx, mm, mod.Name, "parallel_queue_0")
		synctest.Wait()
		assert.Empty(t, waiting)
		cancel()
		assert.Equal(t, queue.Repeat, waitExecutionResult(t, waiting).Status)
		assert.Equal(t, modules.CanRunHelm, mod.GetPhase())
		close(client.resume)
		require.Equal(t, queue.Success, waitExecutionResult(t, running).Status)

		canceled := startModuleRun(ctx, mm, mod.Name, "main")
		require.Equal(t, queue.Repeat, waitExecutionResult(t, canceled).Status)
		require.Equal(t, []int{0}, client.reads)
		restarted := startModuleRun(t.Context(), mm, mod.Name, "main")
		require.Equal(t, queue.Success, waitExecutionResult(t, restarted).Status)
		require.Equal(t, []int{0, 1}, client.reads)
	})
}

func TestModuleRunAfterHelmFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mod := newModuleForRun(t, "example")
		mm, client := newHelmRunManager(t, mod)
		client.firstReadErr = errors.New("release unavailable")

		first := startModuleRun(t.Context(), mm, mod.Name, "parallel_queue_0")
		synctest.Wait()
		second := startModuleRun(t.Context(), mm, mod.Name, "parallel_queue_1")
		synctest.Wait()
		close(client.resume)
		require.Equal(t, queue.Fail, waitExecutionResult(t, first).Status)
		require.Equal(t, queue.Success, waitExecutionResult(t, second).Status)
		require.Equal(t, []int{0, 0}, client.reads)
		require.Len(t, client.upgrades, 1)
		require.NoError(t, mod.GetModuleError())
		require.Equal(t, modules.Ready, mod.GetPhase())
	})
}

func TestModuleRunExecutesStartupHookOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newExecutionFixtureWithConfig(t, `{"configVersion":"v1","onStartup":10,"settings":{"executionMinInterval":"1s","executionBurst":1}}`)
		require.NoError(t, f.manager.RegisterModuleHooks(f.module, nil))
		// Consume the token so the first handler stays in Startup until virtual time advances.
		require.NoError(t, f.module.GetHooks()[0].RateLimitWait(f.ctx))
		first := startModuleRun(f.ctx, f.manager, f.module.Name, "parallel_queue_0")
		synctest.Wait()
		second := startModuleRun(f.ctx, f.manager, f.module.Name, "main")
		synctest.Wait()
		require.Equal(t, modules.Startup, f.module.GetPhase())
		require.Equal(t, queue.Repeat, waitExecutionResult(t, first).Status)
		require.Equal(t, queue.Repeat, waitExecutionResult(t, second).Status)
		require.FileExists(t, f.marker)
		// Only the first handler runs onStartup. The second advances OnStartupDone.
		require.Equal(t, modules.EnableScheduleBindings, f.module.GetPhase())
	})
}
