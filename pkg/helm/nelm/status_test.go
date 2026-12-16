package nelm

import (
	"context"
	"errors"
	"testing"

	"github.com/werf/nelm/v2/pkg/action"
	"github.com/werf/nelm/v2/pkg/release"
)

type statusReader struct {
	t      *testing.T
	status string
	err    error
}

func (s statusReader) LoadRevision(ctx context.Context, rev release.Revision, opts release.LoadRevisionOptions) (*release.RevisionData, error) {
	s.t.Helper()

	if rev.Name != "example" || rev.Namespace != "d8-system" || rev.Version != 0 || ctx != s.t.Context() {
		s.t.Fatal("expected current context and latest revision of d8-system/example")
	}

	if opts.Archive || opts.Resources {
		s.t.Fatal("status lookup should skip chart archive and resources")
	}

	if s.err != nil {
		return nil, s.err
	}

	return &release.RevisionData{Revision: release.Revision{Version: 17, Status: s.status}}, nil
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

			if errors.Is(tc.err, release.ErrReleaseNotFound) {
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
