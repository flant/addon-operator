package nelm

import (
	"context"
	"errors"
	"testing"

	"github.com/werf/nelm/v2/pkg/action"
	helmrelease "github.com/werf/nelm/v2/pkg/helm/pkg/release"
	"github.com/werf/nelm/v2/pkg/release"
)

type statusRelease struct {
	helmrelease.Accessor
	status string
}

func (s statusRelease) Version() int   { return 17 }
func (s statusRelease) Status() string { return s.status }

type statusReader struct {
	t      *testing.T
	status string
	err    error
}

func (s statusReader) GetRelease(ctx context.Context, name string, rev int) (helmrelease.Accessor, error) {
	s.t.Helper()
	if name != "example" || rev != 0 || ctx != s.t.Context() {
		s.t.Fatal("expected current context and latest revision")
	}
	return statusRelease{status: s.status}, s.err
}

func TestLatestStatus(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		err          error
		revision     string
		wantErr      error
	}{
		{"deployed", "deployed", nil, "17", nil},
		{"pending", "pending-upgrade", nil, "17", nil},
		{"failed", "failed", nil, "17", nil},
		{"missing", "", release.ErrReleaseNotFound, "0", nil},
		{"invalid body", "", release.ErrReleaseUndecodable, "", release.ErrReleaseUndecodable},
		{"cancel", "", context.Canceled, "", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rev, status, err := latestStatus(t.Context(), statusReader{t, tc.status, tc.err}, "d8-system", "example")
			if tc.name == "missing" {
				var notFound *action.ReleaseNotFoundError
				if !errors.As(err, &notFound) || notFound.ReleaseName != "example" || notFound.ReleaseNamespace != "d8-system" {
					t.Fatal("missing release lost its identity")
				}
				err = nil
			}
			if rev != tc.revision || status != tc.status || !errors.Is(err, tc.wantErr) {
				t.Fatalf("got (%q, %q, %v)", rev, status, err)
			}
		})
	}
}
