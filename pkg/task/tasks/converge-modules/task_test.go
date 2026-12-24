package convergemodules

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/deckhouse/deckhouse/pkg/log"
	"github.com/stretchr/testify/require"

	"github.com/flant/addon-operator/pkg/addon-operator/converge"
	"github.com/flant/addon-operator/pkg/app"
	"github.com/flant/addon-operator/pkg/task"
	"github.com/flant/addon-operator/pkg/task/functional"
	taskqueue "github.com/flant/addon-operator/pkg/task/queue"
	"github.com/flant/shell-operator/pkg/metric"
	shelloperator "github.com/flant/shell-operator/pkg/shell-operator"
	sh_task "github.com/flant/shell-operator/pkg/task"
	"github.com/flant/shell-operator/pkg/task/queue"
)

func newWaitingQueue(t *testing.T, logger *log.Logger) (*queue.TaskQueue, *converge.ConvergeState) {
	t.Helper()

	metrics := metric.NewStorageMock(t)
	metrics.HistogramObserveMock.Optional().Set(func(string, float64, map[string]string, []float64) {})
	metrics.GaugeSetMock.Optional().Set(func(string, float64, map[string]string) {})
	queues := queue.NewTaskQueueSet().WithMetricStorage(metrics)
	queues.WithContext(t.Context())
	service := taskqueue.NewService(t.Context(), &taskqueue.ServiceConfig{
		Engine: &shelloperator.ShellOperator{TaskQueues: queues},
	}, logger)
	state := converge.NewConvergeState()
	state.SetPhase(converge.WaitDeleteAndRunModules)

	// Leave the scheduled ModuleRun in its parallel queue without completing it.
	queues.NewNamedQueue(fmt.Sprintf(app.ParallelQueueNamePattern, 0), nil)
	scheduler := functional.NewScheduler(t.Context(), service, logger)
	scheduler.Add(&functional.Request{Name: "pending"})
	queues.NewNamedQueue(queue.MainQueueName, func(ctx context.Context, current sh_task.Task) queue.TaskResult {
		return NewTask(current, nil, nil, state, scheduler, service, logger).Handle(ctx)
	})

	return queues.GetMain(), state
}

func TestConvergeModulesWaitForScheduler(t *testing.T) {
	for _, size := range []int{1, 2, 6} {
		t.Run(fmt.Sprintf("tasks=%d", size), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q, _ := newWaitingQueue(t, log.NewNop())
				q.AddLast(converge.NewConvergeModulesTask("startup", converge.OperatorStartup, nil))
				for i := 1; i < size; i++ {
					q.AddLast(converge.NewConvergeModulesTask("change", converge.GlobalValuesChanged, nil))
				}
				initial := q.GetSnapshot()

				calls := 0
				handle := q.Handler
				q.Handler = func(ctx context.Context, current sh_task.Task) queue.TaskResult {
					calls++
					if calls > 20 {
						// Bound the test even if a busy loop prevents virtual time advancing.
						q.Stop()
					}
					return handle(ctx, current)
				}
				q.Start(t.Context())
				time.Sleep(time.Minute - time.Nanosecond)
				synctest.Wait()

				require.Equal(t, 20, calls)
				require.Equal(t, initial, q.GetSnapshot())
				q.Stop()
				time.Sleep(repeatInterval)
				synctest.Wait()
				require.Equal(t, 20, calls)
			})
		})
	}
}

func TestConvergeModulesYieldToPendingWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		q, _ := newWaitingQueue(t, log.NewLogger(log.WithOutput(&logs)))
		startup := converge.NewConvergeModulesTask("startup", converge.OperatorStartup, nil)
		change := converge.NewConvergeModulesTask("change", converge.GlobalValuesChanged, nil)
		first := sh_task.NewTask(task.GlobalHookRun)
		second := sh_task.NewTask(task.ModuleRun)
		q.AddLast(startup, first, change, second)

		var handled []string
		handle := q.Handler
		q.Handler = func(ctx context.Context, current sh_task.Task) queue.TaskResult {
			handled = append(handled, current.GetId())
			if len(handled) > 6 {
				q.Stop()
			}
			if current.GetType() == task.ConvergeModules {
				return handle(ctx, current)
			}
			time.Sleep(time.Second)
			return queue.TaskResult{Status: queue.Success}
		}
		q.Start(t.Context())
		time.Sleep(2 * time.Second)
		synctest.Wait()

		require.Equal(t, []string{startup.GetId(), first.GetId(), change.GetId(), second.GetId(), startup.GetId()}, handled)
		require.Equal(t, []sh_task.Task{startup, change}, q.GetSnapshot())
		require.Equal(t, 1, strings.Count(logs.String(), "functional scheduler not finished"))

		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, handled, 6)
		require.Equal(t, 2, strings.Count(logs.String(), "functional scheduler not finished"))
	})
}

func TestConvergeModulesRestartResetsSchedulerDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q, state := newWaitingQueue(t, log.NewNop())
		current := converge.NewConvergeModulesTask("startup", converge.OperatorStartup, nil)
		q.AddLast(current)
		require.Equal(t, repeatInterval, q.Handler(t.Context(), current).DelayBeforeNextTask)
		time.Sleep(time.Second)
		require.Equal(t, repeatInterval-time.Second, q.Handler(t.Context(), current).DelayBeforeNextTask)

		state.SetPhase(converge.StandBy)
		state.SetPhase(converge.WaitDeleteAndRunModules)
		require.Equal(t, repeatInterval, q.Handler(t.Context(), current).DelayBeforeNextTask)
	})
}
