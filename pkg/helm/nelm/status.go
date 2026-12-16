package nelm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
	"strconv"

	"github.com/werf/nelm/v2/pkg/action"
	"github.com/werf/nelm/v2/pkg/common"
	"github.com/werf/nelm/v2/pkg/kube"
	"github.com/werf/nelm/v2/pkg/release"
)

// LastReleaseStatus reads only the stored release. Keep the error returned for
// missing releases so callers can distinguish absence from storage failures.
//
//nolint:nonamedreturns // The deferred panic handler reports errors through err.
func (c *NelmClient) LastReleaseStatus(name string) (revision, status string, err error) {
	defer func() {
		if v := recover(); v != nil {
			c.logger.Error("panic in LastReleaseStatus", slog.Any("panic", v), slog.String("stack", string(debug.Stack())))
			err = fmt.Errorf("panic in LastReleaseStatus: %v", v)
		}
	}()

	ctx := contextWithModule(context.Background(), name)
	namespace := *c.opts.Namespace

	store, err := openReleaseStorage(ctx, namespace, c.opts.KubeContext, c.opts.HelmDriver)
	if err != nil {
		return "", "", err
	}

	return latestStatus(ctx, store, namespace, name)
}

// Read the release body through nelm's storage so revision selection and
// status match ReleaseGet. Building the CLI result would parse every manifest
// and coalesce chart values, neither of which the monitor uses.
func latestStatus(ctx context.Context, store releaseReader, namespace, name string) (string, string, error) {
	revision := release.Revision{Name: name, Namespace: namespace}

	data, err := store.LoadRevision(ctx, revision, release.LoadRevisionOptions{})
	if err != nil {
		if errors.Is(err, release.ErrReleaseNotFound) {
			return "0", "", fmt.Errorf("failed to get nelm release %q: %w", name, &action.ReleaseNotFoundError{ReleaseName: name, ReleaseNamespace: namespace})
		}

		return "", "", fmt.Errorf("failed to read latest release %q: %w", name, err)
	}

	return strconv.Itoa(data.Revision.Version), data.Revision.Status, nil
}

type releaseReader interface {
	LoadRevision(context.Context, release.Revision, release.LoadRevisionOptions) (*release.RevisionData, error)
}

func openReleaseStorage(ctx context.Context, namespace, kubeContext, driver string) (release.ReleaseStorager, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get home directory: %w", err)
	}

	opts := common.KubeConnectionOptions{KubeContextCurrent: kubeContext}
	opts.ApplyDefaults(home)

	config, err := kube.NewKubeConfig(ctx, kube.KubeConfigOptions{KubeConnectionOptions: opts, KubeContextNamespace: namespace})
	if err != nil {
		return nil, fmt.Errorf("failed to configure Kubernetes: %w", err)
	}

	factory, err := kube.NewClientFactory(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("failed to create Kubernetes clients: %w", err)
	}

	store, err := release.NewReleaseStorage(ctx, namespace, driver, factory, release.ReleaseStorageOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to open release storage: %w", err)
	}

	return store, nil
}
