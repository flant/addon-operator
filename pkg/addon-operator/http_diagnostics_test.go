package addon_operator

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/deckhouse/deckhouse/pkg/log"
	metricsstorage "github.com/deckhouse/deckhouse/pkg/metrics-storage"
	"github.com/stretchr/testify/require"

	"github.com/flant/addon-operator/pkg/addon-operator/converge"
	"github.com/flant/shell-operator/pkg/endpoint"
	shell_operator "github.com/flant/shell-operator/pkg/shell-operator"
)

func TestDiagnosticRootLinks(t *testing.T) {
	serverURL := startDiagnosticAPIServer(t, true, nil)
	response, err := http.Get(serverURL + "/")
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), "go tool pprof profile.pprof")
	require.NotContains(t, string(body), "ADDON_OPERATOR_IP")

	links := regexp.MustCompile(`href="([^"]+)"`).FindAllSubmatch(body, -1)
	var hrefs []string
	for _, link := range links {
		hrefs = append(hrefs, string(link[1]))
	}
	require.ElementsMatch(t, []string{
		"debug/pprof/", "discovery", "metrics", "metrics/hooks", "healthz", "readyz",
	}, hrefs)
}

func TestDiagnosticProfilerRoutes(t *testing.T) {
	// Standby replicas start the API server without the leader-only default routes.
	serverURL := startDiagnosticAPIServer(t, false, nil)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	t.Run("canonical index", func(t *testing.T) {
		response, err := client.Get(serverURL + "/debug/pprof/")
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, http.StatusOK, response.StatusCode)
		require.Empty(t, response.Header.Get("Location"))
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		link := regexp.MustCompile(`href="(goroutine[^"]*)"`).FindSubmatch(body)
		require.Len(t, link, 2)
		reference, err := url.Parse(string(link[1]))
		require.NoError(t, err)
		require.Equal(t, "/debug/pprof/goroutine", response.Request.URL.ResolveReference(reference).Path)
	})

	t.Run("named profile", func(t *testing.T) {
		response, err := client.Get(serverURL + "/debug/pprof/goroutine?debug=1")
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, http.StatusOK, response.StatusCode)
		require.Empty(t, response.Header.Get("Location"))
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.Contains(t, string(body), "goroutine profile:")
	})

	t.Run("index without the trailing slash keeps the query", func(t *testing.T) {
		response, err := client.Get(serverURL + "/debug/pprof?debug=1")
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, http.StatusMovedPermanently, response.StatusCode)
		require.Equal(t, "pprof/?debug=1", response.Header.Get("Location"))
	})

	t.Run("discovery keeps backend paths", func(t *testing.T) {
		response, err := client.Get(serverURL + "/discovery")
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, http.StatusOK, response.StatusCode)
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.Contains(t, string(body), "GET /metrics\n")
		require.Contains(t, string(body), "GET /debug/pprof/*\n")
	})
}

// accessHeader admits a request whose X-Test-Access header names the access that the route requires.
type accessHeader struct{}

func (accessHeader) Require(access endpoint.Access) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Test-Access") != string(access) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// Each route of the API listener names the access it requires. The probes are open to any caller.
func TestAPIRoutesAccess(t *testing.T) {
	serverURL := startDiagnosticAPIServer(t, true, accessHeader{})
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	for path, required := range map[string]endpoint.Access{
		"/healthz":         "",
		"/readyz":          "",
		"/":                endpoint.AccessDebug,
		"/status/converge": endpoint.AccessDebug,
		"/discovery":       endpoint.AccessDebug,
		"/debug/pprof/":    endpoint.AccessDebug,
		"/debug/pprof":     endpoint.AccessDebug,
		"/metrics":         endpoint.AccessMetrics,
		"/metrics/hooks":   endpoint.AccessMetrics,
	} {
		for _, access := range []endpoint.Access{"", endpoint.AccessDebug, endpoint.AccessMetrics} {
			request, err := http.NewRequest(http.MethodGet, serverURL+path, nil)
			require.NoError(t, err)
			request.Header.Set("X-Test-Access", string(access))
			response, err := client.Do(request)
			require.NoError(t, err)
			// A drained connection is reused, so no unused connection delays the shutdown.
			_, err = io.Copy(io.Discard, response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())

			admitted := required == "" || required == access
			require.Equalf(t, !admitted, response.StatusCode == http.StatusForbidden,
				"GET %s with access %q answered %d", path, access, response.StatusCode)
		}
	}
}

func startDiagnosticAPIServer(t *testing.T, registerDefaultRoutes bool, authorizer endpoint.Authorizer) string {
	t.Helper()
	t.Setenv("FLANT_KUBE_CLIENT_IN_MEMORY_DISCOVERY_CACHE", "true")
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	// Client initialization needs a config, but these HTTP routes make no Kubernetes requests.
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters:
- name: diagnostic-test
  cluster:
    server: http://127.0.0.1:1
contexts:
- name: diagnostic-test
  context:
    cluster: diagnostic-test
current-context: diagnostic-test
`), 0600))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	_, port, err := net.SplitHostPort(address)
	require.NoError(t, err)
	require.NoError(t, listener.Close())

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	engine := shell_operator.NewBareShellOperator(ctx,
		shell_operator.WithLogger(log.NewNop()),
		shell_operator.WithMetricStorage(metricsstorage.NewMetricStorage(metricsstorage.WithNewRegistry())),
	)
	kubeConfig := shell_operator.KubeClientConfig{Config: kubeconfig}
	require.NoError(t, engine.AssembleCommonOperator("127.0.0.1", port, nil, kubeConfig, kubeConfig))
	op := &AddonOperator{ctx: ctx, engine: engine, ConvergeState: converge.NewConvergeState()}
	if registerDefaultRoutes {
		op.registerDefaultRoutes()
	}
	op.SetHTTPListeners(nil, authorizer)
	op.StartAPIServer()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, engine.APIServer.Shutdown(ctx))
	})

	serverURL := "http://" + address
	require.Eventually(t, func() bool {
		response, err := http.Get(serverURL + "/readyz")
		if err != nil {
			return false
		}
		defer response.Body.Close()
		_, err = io.Copy(io.Discard, response.Body)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	return serverURL
}
