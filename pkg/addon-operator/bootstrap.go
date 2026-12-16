package addon_operator

import (
	"fmt"
	"log/slog"

	"github.com/deckhouse/deckhouse/pkg/log"

	"github.com/flant/addon-operator/pkg"
	"github.com/flant/addon-operator/pkg/app"
	"github.com/flant/addon-operator/pkg/kube_config_manager"
	"github.com/flant/addon-operator/pkg/kube_config_manager/backend"
	"github.com/flant/addon-operator/pkg/metrics"
	"github.com/flant/addon-operator/pkg/module_manager"
	"github.com/flant/addon-operator/pkg/task"
	taskservice "github.com/flant/addon-operator/pkg/task/service"
	"github.com/flant/shell-operator/pkg/debug"
)

func (op *AddonOperator) bootstrap() error {
	// Log application startup message
	log.Info(app.AppStartMessage)

	// Log the path where modules will be searched
	log.Info("Search modules",
		slog.String(pkg.LogKeyPath, app.ModulesDir))

	// Log the namespace in which the operator will work
	log.Info("Addon-operator namespace",
		slog.String(pkg.LogKeyNamespace, op.DefaultNamespace))

	if err := op.initModuleManagerAndDebugRoutes(op.DebugServer); err != nil {
		return fmt.Errorf("assemble operator: %w", err)
	}

	cfg := &taskservice.TaskHandlerServiceConfig{
		Engine:               op.engine,
		ParallelTaskChannels: op.parallelTaskChannels,
		Helm:                 op.Helm,
		HelmResourcesManager: op.HelmResourcesManager,
		ModuleManager:        op.ModuleManager,
		MetricStorage:        op.MetricStorage,
		KubeConfigManager:    op.KubeConfigManager,
		ConvergeState:        op.ConvergeState,
		CRDExtraLabels:       op.CRDExtraLabels,
	}

	op.TaskService = taskservice.NewTaskHandlerService(op.ctx, cfg, op.Logger)

	return nil
}

// Assemble configures the module manager, debug routes, metrics and admission server.
func (op *AddonOperator) Assemble(debugServer *debug.Server) error {
	op.startAdmissionAndMetrics()
	return op.initModuleManagerAndDebugRoutes(debugServer)
}

func (op *AddonOperator) startAdmissionAndMetrics() {
	// Start the admission server if enabled in application configuration
	if app.AdmissionServerEnabled {
		op.AdmissionServer.start(op.ctx)
	}

	// Start background updaters for metrics
	metrics.StartLiveTicksUpdater(op.engine.MetricStorage)
	metrics.StartTasksQueueLengthUpdater(op.engine.MetricStorage, op.engine.TaskQueues, func(metadata interface{}) (string, string) {
		hm, ok := metadata.(task.HookMetadata)
		if !ok {
			return "", ""
		}

		return hm.ModuleName, hm.HookName
	})
}

func (op *AddonOperator) initModuleManagerAndDebugRoutes(debugServer *debug.Server) error {
	// Register debug HTTP endpoints to inspect internal state
	op.engine.RegisterDebugQueueRoutes(debugServer)
	op.engine.RegisterDebugConfigRoutes(debugServer, op.runtimeConfig)
	op.RegisterDebugGlobalRoutes(debugServer)
	op.RegisterDebugModuleRoutes(debugServer)
	op.RegisterDiscoveryRoute(debugServer)

	// Initialize the module manager which handles modules lifecycle
	if err := op.InitModuleManager(); err != nil {
		return err
	}

	// Register graph visualization routes after module manager is initialized
	op.RegisterDebugGraphRoutes(debugServer)

	return nil
}

// SetupKubeConfigManager sets manager, which reads configuration for Modules from a cluster
func (op *AddonOperator) SetupKubeConfigManager(bk backend.ConfigHandler) {
	if op.KubeConfigManager != nil {
		log.Warn("KubeConfigManager is already set")
		// return if kube config manager is already set
		return
	}

	op.KubeConfigManager = kube_config_manager.NewKubeConfigManager(op.ctx, bk, op.runtimeConfig, op.Logger.Named("kube-config-manager"))
}

func (op *AddonOperator) SetupModuleManager(modulesDir string, globalHooksDir string, tempDir string) {
	// Create manager that runs modules and hooks.
	dirConfig := module_manager.DirectoryConfig{
		ModulesDir:     modulesDir,
		GlobalHooksDir: globalHooksDir,
		TempDir:        tempDir,
		ChrootDir:      app.ShellChrootDir,
	}

	deps := module_manager.ModuleManagerDependencies{
		KubeObjectPatcher:    op.engine.ObjectPatcher,
		KubeEventsManager:    op.engine.KubeEventsManager,
		KubeConfigManager:    op.KubeConfigManager,
		ScheduleManager:      op.engine.ScheduleManager,
		Helm:                 op.Helm,
		HelmResourcesManager: op.HelmResourcesManager,
		MetricStorage:        op.engine.MetricStorage,
		HookMetricStorage:    op.engine.HookMetricStorage,
		TaskQueues:           op.engine.TaskQueues,
	}

	cfg := module_manager.ModuleManagerConfig{
		DirectoryConfig: dirConfig,
		Dependencies:    deps,
	}

	op.ModuleManager = module_manager.NewModuleManager(op.ctx, &cfg, op.Logger.Named("module-manager"))
}
