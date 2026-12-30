package module_manager

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/deckhouse/deckhouse/pkg/log"
	"github.com/stretchr/testify/require"

	"github.com/flant/addon-operator/pkg/module_manager/models/modules"
	"github.com/flant/addon-operator/pkg/module_manager/scheduler/extenders/static"
	"github.com/flant/addon-operator/pkg/utils"
)

func NewModuleManagerForExecutionTest(t *testing.T, ctx context.Context, module *modules.BasicModule, deps ModuleManagerDependencies, others ...*modules.BasicModule) *ModuleManager {
	t.Helper()

	dir := t.TempDir()
	mods := append([]*modules.BasicModule{module}, others...)
	enabled := make(utils.Values, len(mods))
	for _, mod := range mods {
		enabled[utils.ModuleNameToValuesKey(mod.GetName())+utils.EnabledSuffix] = true
	}
	values, err := enabled.YamlBytes()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "values.yaml"), values, 0o600))
	extender, err := static.NewExtender(dir)
	require.NoError(t, err)

	mm := NewModuleManager(ctx, &ModuleManagerConfig{
		DirectoryConfig: DirectoryConfig{TempDir: dir},
		Dependencies:    deps,
	}, log.NewNop())
	mm.modules.Add(mods...)
	for _, mod := range mods {
		require.NoError(t, mm.moduleScheduler.AddModuleVertex(mod))
	}
	require.NoError(t, mm.moduleScheduler.AddExtender(extender))
	require.NoError(t, mm.moduleScheduler.ApplyExtenders("Static"))
	require.NoError(t, mm.moduleScheduler.Initialize())
	mm.moduleScheduler.RecalculateGraph(nil)
	for _, mod := range mods {
		require.True(t, mm.IsModuleEnabled(mod.GetName()))
	}
	t.Cleanup(mm.Stop)
	return mm
}
