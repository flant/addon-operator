package addon_operator

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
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
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection"

	"github.com/flant/addon-operator/pkg/addon-operator/converge"
	"github.com/flant/addon-operator/pkg/app"
	"github.com/flant/shell-operator/pkg/api"
	shell_operator "github.com/flant/shell-operator/pkg/shell-operator"
)

func TestDiagnosticRootLinks(t *testing.T) {
	serverURL := startDiagnosticAPIServer(t, nil, nil)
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

func TestConvergeStatusBeforeStartup(t *testing.T) {
	serverURL := startDiagnosticAPIServer(t, nil, nil)
	response, err := http.Get(serverURL + "/status/converge")
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, "STARTUP_CONVERGE_NOT_STARTED\n", string(body))
}

func TestDiagnosticProfilerRoutes(t *testing.T) {
	serverURL := startDiagnosticAPIServer(t, nil, nil)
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
		for _, path := range []string{"/", "/healthz", "/status/converge", "/metrics"} {
			require.Contains(t, string(body), "GET "+path+"\n")
		}
		require.Contains(t, string(body), "GET /debug/pprof/*\n")
	})
}

func testProtectionConfig(t *testing.T, cert tls.Certificate) api.ProtectionConfig {
	t.Helper()
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600))

	return api.ProtectionConfig{
		CertFile: certFile, KeyFile: keyFile,
		Debug:   auth.ResourceAttributes{Namespace: "operator", Resource: "deployments", Subresource: "debug"},
		Metrics: auth.ResourceAttributes{Namespace: "operator", Resource: "deployments", Subresource: "metrics"},
	}
}

// A test token names the single subresource its holder may access.
func reviewServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /apis/authentication.k8s.io/v1/tokenreviews", func(w http.ResponseWriter, r *http.Request) {
		var review authenticationv1.TokenReview
		if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		review.Status.Authenticated = review.Spec.Token == "debug" || review.Spec.Token == "metrics"
		review.Status.User.Username = review.Spec.Token
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(review)
	})
	mux.HandleFunc("POST /apis/authorization.k8s.io/v1/subjectaccessreviews", func(w http.ResponseWriter, r *http.Request) {
		var review authorizationv1.SubjectAccessReview
		if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		review.Status.Allowed = review.Spec.ResourceAttributes.Subresource == review.Spec.User
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(review)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// Each route of the API listener names the access it requires. The probes are open to any caller.
func TestAPIRoutesAccess(t *testing.T) {
	// The fixture lends its certificate to the listener and its trust to the client.
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(fixture.Close)
	cfg := testProtectionConfig(t, fixture.TLS.Certificates[0])
	serverURL := startDiagnosticAPIServer(t, &cfg, nil)
	client := fixture.Client()
	t.Cleanup(client.CloseIdleConnections)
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

			want := http.StatusOK
			switch {
			case required != "" && access == "":
				want = http.StatusUnauthorized
			case required != "" && required != access:
				want = http.StatusForbidden
			case path == "/readyz":
				want = http.StatusInternalServerError // No startup converge yet.
			case path == "/debug/pprof":
				want = http.StatusMovedPermanently
			}
			require.Equalf(t, want, response.StatusCode, "GET %s with access %q", path, access)
		}
	}
}

func diagnosticKubeconfig(t *testing.T) string {
	t.Helper()
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	// Operator assembly needs a kubeconfig before the test supplies its review server.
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

	return kubeconfig
}

func startDiagnosticAPIServer(t *testing.T, cfg *api.ProtectionConfig, elector *leaderelection.LeaderElector, opts ...Option) string {
	t.Helper()
	t.Setenv("FLANT_KUBE_CLIENT_IN_MEMORY_DISCOVERY_CACHE", "true")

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
	config := &app.Config{
		App:  app.AppSettings{ListenAddress: "127.0.0.1", ListenPort: port},
		Kube: app.KubeSettings{Config: diagnosticKubeconfig(t)},
	}
	require.NoError(t, engine.AssembleDependenciesFromConfig(ShellOperatorConfig(config), nil))
	require.Nil(t, engine.APIServer)
	op := &AddonOperator{
		ctx: ctx, engine: engine, config: config, LeaderElector: elector,
		ConvergeState: converge.NewConvergeState(), MetricStorage: engine.MetricStorage, Logger: log.NewNop(),
	}
	for _, opt := range opts {
		opt(op)
	}

	scheme := "http"
	if cfg == nil {
		op.StartAPIServer()
	} else {
		reviews := rest.CopyConfig(engine.KubeClient.RestConfig())
		reviews.Host = reviewServer(t).URL
		reviews.ContentType = "application/json"
		reviews.AcceptContentTypes = "application/json"
		engine.KubeClient.WithRestConfig(reviews)
		require.NoError(t, op.StartProtectedAPIServer(*cfg))
		scheme = "https"
	}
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
	return scheme + "://" + address
}
