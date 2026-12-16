package kind

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gofrs/uuid/v5"

	bindingcontext "github.com/flant/shell-operator/pkg/hook/binding_context"
)

func prepareBindingContextFile(dir, module, hook string, list bindingcontext.BindingContextList) (string, error) {
	path := filepath.Join(dir, fmt.Sprintf("%s.module-hook-%s-binding-context-%s.json", module, hook, uuid.Must(uuid.NewV4()).String()))

	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", fmt.Errorf("failed to create binding context file: %w", err)
	}

	writeErr := list.WriteJson(f)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return "", fmt.Errorf("failed to write binding context file: %w", errors.Join(err, os.Remove(path)))
	}

	return path, nil
}
