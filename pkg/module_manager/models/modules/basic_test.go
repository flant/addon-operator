package modules

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/deckhouse/deckhouse/pkg/log"
	metricsstorage "github.com/deckhouse/deckhouse/pkg/metrics-storage"
	sdkutils "github.com/deckhouse/module-sdk/pkg/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flant/addon-operator/pkg/module_manager/models/hooks"
	"github.com/flant/addon-operator/pkg/utils"
	"github.com/flant/shell-operator/pkg/hook/controller"
	sh_op_types "github.com/flant/shell-operator/pkg/hook/types"
	objectpatch "github.com/flant/shell-operator/pkg/kube/object_patch"
)

func TestHandleModulePatch(t *testing.T) {
	valuesStr := `
foo:
  bar: baz
`
	value, err := utils.NewValuesFromBytes([]byte(valuesStr))
	require.NoError(t, err)
	bm, err := NewBasicModule("test-1", "/tmp/test", 100, value, nil, nil)
	require.NoError(t, err)

	patch := utils.ValuesPatch{Operations: []*sdkutils.ValuesPatchOperation{
		{
			Op:    "add",
			Path:  "/test1/foo/xxx",
			Value: json.RawMessage(`"yyy"`),
		},
		{
			Op:    "remove",
			Path:  "/test1/foo/bar",
			Value: json.RawMessage(`"zxc"`),
		},
	}}
	res, err := bm.handleModuleValuesPatch(bm.GetValues(true), patch)
	require.NoError(t, err)
	assert.True(t, res.ValuesChanged)
	assert.YAMLEq(t, `
foo:
  xxx: yyy
`,
		res.Values.AsString("yaml"))
}

func TestConvertHookName(t *testing.T) {
	name, err := normalizeHookPath("/modules/console/v1.35.3", "/modules/console/v1.35.3/hooks/https/copy_cert.py")
	require.NoError(t, err)
	require.Equal(t, "hooks/https/copy_cert.py", name)
}

func TestHookNameNormalizedInStorage(t *testing.T) {
	modulePath := "/tmp/modules/console/v1.2.3"
	err := os.MkdirAll(filepath.Join(modulePath, "hooks/https"), 0o755)
	require.NoError(t, err)

	hookPath := filepath.Join(modulePath, "hooks/https/test_hook.py")
	err = os.WriteFile(hookPath, []byte(`#!/usr/bin/env python3
import sys
import yaml

if "--config" in sys.argv:
    print(yaml.dump({
        "configVersion": "v1",
        "onStartup": 10
    }))
    sys.exit(0)
sys.exit(0)
`), 0o755)
	require.NoError(t, err)

	defer os.RemoveAll("/tmp/modules")

	valuesStr := `
foo:
  bar: baz
`
	value, err := utils.NewValuesFromBytes([]byte(valuesStr))
	require.NoError(t, err)

	bm, err := NewBasicModule("console", modulePath, 10, value, nil, nil)
	require.NoError(t, err)

	bm.WithDependencies(&hooks.HookExecutionDependencyContainer{})

	_, err = bm.RegisterHooks(log.NewLogger())
	require.NoError(t, err)

	hooks := bm.GetHooks()
	require.Len(t, hooks, 1)
	require.Equal(t, "hooks/https/test_hook.py", hooks[0].GetName())
}

func TestHookErrorsSummary(t *testing.T) {
	bm := &BasicModule{
		Name:  "test",
		Path:  "/mod/path",
		state: &moduleState{hookErrors: make(map[string]error)},
	}
	bm.SaveHookError("hooks/https/test.py", errors.New("fail"))

	summary := bm.GetHookErrorsSummary()
	require.Contains(t, summary, "hooks/https/test.py: fail")
}

type noopConfigManager struct{}

func (*noopConfigManager) SaveConfigValues(string, utils.Values) error { return nil }

type noopValuesGetter struct{}

func (*noopValuesGetter) GetValues(bool) utils.Values       { return utils.Values{} }
func (*noopValuesGetter) GetConfigValues(bool) utils.Values { return utils.Values{} }

func TestRunHookByNameWorksWithNormalizedName(t *testing.T) {
	modulePath := "/tmp/modules/console/v1.2.3"
	hookPath := filepath.Join(modulePath, "hooks/test.sh")
	require.NoError(t, os.MkdirAll(filepath.Dir(hookPath), 0o755))

	err := os.WriteFile(hookPath, []byte(`#!/bin/sh
if [ "$1" = "--config" ]; then
  echo '{"configVersion":"v1","onStartup":10}'
  exit 0
fi
exit 0
`), 0o755)
	require.NoError(t, err)

	defer os.RemoveAll("/tmp/modules")

	bm, err := NewBasicModule("example", modulePath, 1, utils.Values{}, nil, nil)
	require.NoError(t, err)

	logger := log.NewLogger()
	storage := metricsstorage.NewMetricStorage(
		metricsstorage.WithLogger(logger),
	)

	bm.WithDependencies(&hooks.HookExecutionDependencyContainer{
		HookMetricsStorage: storage,
		MetricStorage:      storage,
		KubeObjectPatcher:  objectpatch.NewObjectPatcher(nil, logger),
		KubeConfigManager:  &noopConfigManager{},
		GlobalValuesGetter: &noopValuesGetter{},
	})
	_, err = bm.RegisterHooks(logger)
	require.NoError(t, err)

	for _, h := range bm.GetHooks() {
		h.WithHookController(controller.NewHookController())
	}
	for _, h := range bm.GetHooks() {
		t.Logf("Hook: %s", h.GetName())
		t.Logf("  HookController nil? %v", h.GetHookController() == nil)
	}

	_, _, err = bm.RunHookByName(context.TODO(), "hooks/test.sh", sh_op_types.OnStartup, nil, map[string]string{})
	require.NoError(t, err)

	found := false
	for _, h := range bm.GetHooks() {
		if h.GetName() == "hooks/test.sh" {
			found = true
		}
	}
	require.True(t, found, "hook 'hooks/test.sh' should be registered")
}

func TestHooksOutsideHooksDirAreNotRegistered(t *testing.T) {
	modulePath := "/tmp/modules/example/v1.2.3"
	hookPath := filepath.Join(modulePath, "customHooks", "invalid_hook.sh")

	err := os.MkdirAll(filepath.Dir(hookPath), 0o755)
	require.NoError(t, err)

	err = os.WriteFile(hookPath, []byte(`#!/bin/sh
if [ "$1" = "--config" ]; then
  echo '{"configVersion":"v1","onStartup":10}'
  exit 0
fi
exit 0
`), 0o755)
	require.NoError(t, err)
	defer os.RemoveAll("/tmp/modules")

	bm, err := NewBasicModule("example", modulePath, 1, utils.Values{}, nil, nil)
	require.NoError(t, err)

	logger := log.NewLogger()
	storage := metricsstorage.NewMetricStorage(
		metricsstorage.WithLogger(logger),
	)

	bm.WithLogger(logger)
	bm.WithDependencies(&hooks.HookExecutionDependencyContainer{
		HookMetricsStorage: storage,
		MetricStorage:      storage,
		KubeObjectPatcher:  objectpatch.NewObjectPatcher(nil, logger),
		KubeConfigManager:  &noopConfigManager{},
		GlobalValuesGetter: &noopValuesGetter{},
	})

	_, err = bm.RegisterHooks(logger)
	require.NoError(t, err)

	hooks := bm.GetHooks()
	for _, h := range hooks {
		t.Logf("Registered: %s", h.GetName())
	}
	require.Empty(t, hooks, "Hooks outside 'hooks/' dir should not be registered")
}

func TestIsFileBatchHook(t *testing.T) {
	hookPath := "./testdata/batchhook"

	err := os.WriteFile(hookPath, []byte(`#!/bin/bash
if [ "${1}" == "hook" ] && [ "${2}" == "list" ]; then
	echo "Found 3 items"
fi
`), 0o555)
	require.NoError(t, err)

	defer os.Remove(hookPath)

	fileInfo, err := os.Stat(hookPath)
	require.NoError(t, err)

	err = IsFileBatchHook("moduleName", hookPath, fileInfo)
	require.NoError(t, err)
}

func stubDeps(logger *log.Logger) *hooks.HookExecutionDependencyContainer {
	st := metricsstorage.NewMetricStorage(
		metricsstorage.WithLogger(logger),
	)
	return &hooks.HookExecutionDependencyContainer{
		HookMetricsStorage: st,
		MetricStorage:      st,
		KubeObjectPatcher:  objectpatch.NewObjectPatcher(nil, logger),
		GlobalValuesGetter: &noopValuesGetter{},
		KubeConfigManager:  &noopConfigManager{},
	}
}

func TestRunEnabledScriptTrue(t *testing.T) {
	tmpModuleDir := t.TempDir()
	enabledPath := filepath.Join(tmpModuleDir, "enabled")

	require.NoError(t, os.WriteFile(enabledPath, []byte(`#!/bin/sh
echo "true" > "$MODULE_ENABLED_RESULT"
exit 0
`), 0o755))

	bm, err := NewBasicModule("example", tmpModuleDir, 1, utils.Values{}, nil, nil)
	require.NoError(t, err)

	logger := log.NewLogger()
	bm.WithLogger(logger)
	bm.WithDependencies(stubDeps(logger))

	ok, err := bm.RunEnabledScript(context.TODO(), t.TempDir(), nil, map[string]string{})
	require.NoError(t, err)
	require.True(t, ok, "Module should be enabled")

	require.NotNil(t, bm.GetEnabledScriptResult())
	require.True(t, *bm.GetEnabledScriptResult())
	r := bm.GetEnabledScriptReason()
	require.Nil(t, r)
}

func TestRunEnabledScriptFalseWithReason(t *testing.T) {
	tmpModuleDir := t.TempDir()
	enabledPath := filepath.Join(tmpModuleDir, "enabled")

	require.NoError(t, os.WriteFile(enabledPath, []byte(`#!/bin/sh
echo "false" > "$MODULE_ENABLED_RESULT"
echo "Kubernetes version is too low" > "$MODULE_ENABLED_REASON"
exit 0
`), 0o755))

	bm, err := NewBasicModule("example", tmpModuleDir, 1, utils.Values{}, nil, nil)
	require.NoError(t, err)

	logger := log.NewLogger()
	bm.WithLogger(logger)
	bm.WithDependencies(stubDeps(logger))

	ok, err := bm.RunEnabledScript(context.TODO(), t.TempDir(), nil, map[string]string{})
	require.NoError(t, err)
	require.False(t, ok, "Module should be disabled")

	require.NotNil(t, bm.GetEnabledScriptResult())
	require.False(t, *bm.GetEnabledScriptResult())

	erGetter := bm.GetEnabledScriptReason()
	require.NotNil(t, erGetter)
	require.Equal(t, "Kubernetes version is too low", *erGetter)
}

// TestHasReadinessNotSetOnFailedRegistration tests that hasReadiness is only set
// after successful hook registration. This prevents stale hasReadiness state when
// registration is retried after an error (e.g., in AssembleEnvironmentForModule).
func TestHasReadinessNotSetOnFailedRegistration(t *testing.T) {
	tmpModuleDir := t.TempDir()

	bm, err := NewBasicModule("test-readiness-registration", tmpModuleDir, 1, utils.Values{}, nil, nil)
	require.NoError(t, err)

	logger := log.NewLogger()
	bm.WithLogger(logger)
	bm.WithDependencies(stubDeps(logger))

	// Simulate stale state from a previous failed registration attempt
	bm.hasReadiness = true

	// RegisterHooks should overwrite hasReadiness based on actual search results
	_, err = bm.RegisterHooks(logger)
	require.NoError(t, err)

	// hasReadiness should be false (no hooks in empty module)
	require.False(t, bm.hasReadiness, "hasReadiness should reflect actual hooks found")
}

func writeBatchHook(t *testing.T, path, config string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(`#!/bin/sh
[ "$2" = "list" ] && echo "Found 1 items" && exit 0
echo '`+config+`'
`), 0o755))
}

// Batch hook names carry the module and leave out the binary path (every module ships hooks/go-hooks).
// Readiness is registered once, not again as a regular hook.
func TestBatchHookNames(t *testing.T) {
	modulePath := t.TempDir()
	writeBatchHook(t, filepath.Join(modulePath, "hooks", "go-hooks"), `{"version":"v1",
"hooks":[{"configVersion":"v1","onStartup":1,"metadata":{"name":"go/hooks/postgres_credentials_hash"}}],
"readiness":{"configVersion":"v1","metadata":{"name":"readiness"}}}`)

	bm, err := NewBasicModule("managed-postgres", modulePath, 1, utils.Values{}, nil, nil)
	require.NoError(t, err)
	bm.WithLogger(log.NewNop())

	res, err := bm.searchModuleBatchHooks()
	require.NoError(t, err)

	names := make([]string, 0, len(res.Hooks))
	for _, h := range res.Hooks {
		names = append(names, h.GetName())
	}
	assert.ElementsMatch(t, []string{"managed-postgres:readiness", "managed-postgres:go/hooks/postgres_credentials_hash:0"}, names)
	assert.True(t, res.HasReadiness)
}

// Two binaries reporting the same hook would get the same name, and HooksStorage.AddHook would silently
// drop the first one, so the second one gets its binary path in the name.
func TestBatchHookDuplicateNameGetsBinaryPath(t *testing.T) {
	modulePath := t.TempDir()
	cfg := `{"version":"v1","hooks":[{"configVersion":"v1","onStartup":1,"metadata":{"name":"go/hooks/ensure_crds"}}]}`
	writeBatchHook(t, filepath.Join(modulePath, "hooks", "go-hooks"), cfg)
	writeBatchHook(t, filepath.Join(modulePath, "hooks", "migrate", "batch"), cfg)

	bm, err := NewBasicModule("managed-postgres", modulePath, 1, utils.Values{}, nil, nil)
	require.NoError(t, err)
	bm.WithLogger(log.NewNop())

	res, err := bm.searchModuleBatchHooks()
	require.NoError(t, err)

	names := make([]string, 0, len(res.Hooks))
	for _, h := range res.Hooks {
		names = append(names, h.GetName())
	}
	assert.Equal(t, []string{
		"managed-postgres:go/hooks/ensure_crds:0",
		"managed-postgres:hooks/migrate/batch:go/hooks/ensure_crds:0",
	}, names)
}
