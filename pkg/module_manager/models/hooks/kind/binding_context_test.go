package kind

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/deckhouse/deckhouse/pkg/log"
	"github.com/flant/addon-operator/pkg/utils"
	bindingcontext "github.com/flant/shell-operator/pkg/hook/binding_context"
)

func TestPrepareBindingContextFile(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		list bindingcontext.BindingContextList
	}{
		{"empty", bindingcontext.BindingContextList{}},
		{"null", nil},
		{"snapshot", bindingcontext.BindingContextList{{"binding": "pods", "snapshots": map[string]any{"pods": []any{map[string]any{"filterResult": "<pod>"}}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want, err := tc.list.Json()
			if err != nil {
				t.Fatal(err)
			}
			path, err := prepareBindingContextFile(dir, "module", "hook", tc.list)
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(bytes.TrimSuffix(got, []byte("\n")), want) {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}
func TestPrepareBindingContextFileErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := prepareBindingContextFile(filepath.Join(dir, "missing"), "module", "hook", nil); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected missing directory, got %v", err)
	}
	if _, err := prepareBindingContextFile(dir, "module", "hook", bindingcontext.BindingContextList{{"bad": make(chan bool)}}); err == nil {
		t.Fatal("expected encoding error")
	}
	checkEmptyDir(t, dir)
}
func TestHookCleanupAfterPreparationFailure(t *testing.T) {
	logger := log.NewNop()
	batch := NewBatchHook("batch", "", "module", "id", false, false, logger)
	shell := NewShellHook("shell", "", "module", false, false, logger)
	dir := t.TempDir()
	batch.TmpDir = dir
	shell.TmpDir = dir
	for _, tc := range []struct {
		name    string
		execute func(context.Context, string, []bindingcontext.BindingContext, string, utils.Values, utils.Values, map[string]string) (*HookResult, error)
	}{
		{"batch", batch.Execute},
		{"shell", shell.Execute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.execute(t.Context(), "v1", nil, "module", utils.Values{}, utils.Values{"bad": make(chan int)}, nil)
			if err == nil {
				t.Fatal("expected encoding error")
			}
			checkEmptyDir(t, dir)
		})
	}
}
func checkEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("temporary files left behind: %v", entries)
	}
}
