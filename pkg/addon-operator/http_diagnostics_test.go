package addon_operator

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	auth "github.com/deckhouse/deckhouse/pkg/kube-rbac-auth"
	"github.com/deckhouse/deckhouse/pkg/log"
	metricsstorage "github.com/deckhouse/deckhouse/pkg/metrics-storage"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/flant/addon-operator/pkg/addon-operator/converge"
	"github.com/flant/shell-operator/pkg/api"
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

// newTestListeners serves the certificate. A bearer token that names an access holds that access.
func newTestListeners(t *testing.T, cert tls.Certificate) *api.TCPListeners {
	t.Helper()
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600))

	resources := map[api.Access]auth.ResourceAttributes{
		api.AccessDebug:   {Namespace: "operator", Resource: "deployments", Subresource: "debug"},
		api.AccessMetrics: {Namespace: "operator", Resource: "deployments", Subresource: "metrics"},
	}
	client := fake.NewClientset()
	client.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview).DeepCopy()
		_, known := resources[api.Access(review.Spec.Token)]
		review.Status.Authenticated = known
		review.Status.User.Username = review.Spec.Token

		return true, review, nil
	})
	client.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
		granted := resources[api.Access(review.Spec.User)]
		review.Status.Allowed = review.Spec.ResourceAttributes.Subresource == granted.Subresource

		return true, review, nil
	})

	listeners, err := api.NewTCPListeners(
		api.TCPConfig{
			CertFile: certFile,
			KeyFile:  keyFile,
			Debug:    resources[api.AccessDebug],
			Metrics:  resources[api.AccessMetrics],
		},
		client,
		metricsstorage.NewMetricStorage(metricsstorage.WithNewRegistry()),
		log.NewNop(),
	)
	require.NoError(t, err)

	return listeners
}

// Each route of the API listener names the access it requires. The probes are open to any caller.
func TestAPIRoutesAccess(t *testing.T) {
	// The fixture lends its certificate to the listener and its trust to the client.
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(fixture.Close)
	serverURL := startDiagnosticAPIServer(t, true, newTestListeners(t, fixture.TLS.Certificates[0]))
	client := fixture.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	for path, required := range map[string]api.Access{
		"/healthz":         "",
		"/readyz":          "",
		"/":                api.AccessDebug,
		"/status/converge": api.AccessDebug,
		"/discovery":       api.AccessDebug,
		"/debug/pprof/":    api.AccessDebug,
		"/debug/pprof":     api.AccessDebug,
		"/metrics":         api.AccessMetrics,
		"/metrics/hooks":   api.AccessMetrics,
	} {
		for _, access := range []api.Access{"", api.AccessDebug, api.AccessMetrics} {
			request, err := http.NewRequest(http.MethodGet, serverURL+path, nil)
			require.NoError(t, err)
			if access != "" {
				request.Header.Set("Authorization", "Bearer "+string(access))
			}
			response, err := client.Do(request)
			require.NoError(t, err)
			// A drained connection is reused, so no unused connection delays the shutdown.
			_, err = io.Copy(io.Discard, response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())

			admitted := required == "" || required == access
			rejection := http.StatusForbidden
			if access == "" {
				rejection = http.StatusUnauthorized
			}
			require.Equalf(t, !admitted, response.StatusCode == rejection,
				"GET %s with access %q answered %d", path, access, response.StatusCode)
		}
	}
}

// startDiagnosticAPIServer serves plain HTTP without listeners and HTTPS with them.
func startDiagnosticAPIServer(t *testing.T, registerDefaultRoutes bool, listeners *api.TCPListeners) string {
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
	op.tcp = listeners
	op.StartAPIServer()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, engine.APIServer.Shutdown(ctx))
	})

	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", address)
		if err != nil {
			return false
		}
		return conn.Close() == nil
	}, 5*time.Second, 10*time.Millisecond)
	if listeners.TLS() {
		return "https://" + address
	}
	return "http://" + address
}
