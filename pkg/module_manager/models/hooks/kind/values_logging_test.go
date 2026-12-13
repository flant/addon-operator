package kind

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/deckhouse/deckhouse/pkg/log"
	"github.com/flant/addon-operator/pkg/utils"
)

type yamlProbe struct{ calls int }

func (p *yamlProbe) MarshalYAML() (any, error) { p.calls++; return "yaml-marker", nil }

func TestHookValuesLogging(t *testing.T) {
	for _, tc := range []struct {
		name  string
		level slog.Level
		want  int
	}{
		{"info", slog.LevelInfo, 0},
		{"debug", slog.LevelDebug, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			logger := log.NewLogger(log.WithLevel(tc.level), log.WithOutput(&output))
			batch := NewBatchHook("batch", "", "module", "id", false, false, logger)
			shell := NewShellHook("shell", "", "module", false, false, logger)
			batch.TmpDir = t.TempDir()
			shell.TmpDir = t.TempDir()
			for _, hook := range []struct {
				name  string
				write func(string, utils.Values) (string, error)
			}{
				{"batch/values", batch.prepareValuesJsonFile},
				{"batch/config", batch.prepareConfigValuesJsonFile},
				{"shell/values", shell.prepareValuesJsonFile},
				{"shell/config", shell.prepareConfigValuesJsonFile},
			} {
				t.Run(hook.name, func(t *testing.T) {
					output.Reset()
					p := new(yamlProbe)
					path, err := hook.write("module", utils.Values{"probe": p})
					if err != nil {
						t.Fatal(err)
					}
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if string(data) != `{"probe":{}}` {
						t.Fatalf("unexpected values JSON %s", data)
					}
					if p.calls != tc.want {
						t.Errorf("MarshalYAML called %d times, want %d", p.calls, tc.want)
					}
					if strings.Contains(output.String(), "yaml-marker") != (tc.want == 1) {
						t.Errorf("unexpected log output %q", output.String())
					}
				})
			}
		})
	}
}
