package addon_operator

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/deckhouse/deckhouse/pkg/log"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/client-go/util/cert"

	"github.com/flant/addon-operator/pkg/addon-operator/converge"
	"github.com/flant/addon-operator/pkg/app"
)

func TestReadinessLeaderCheck(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests atomic.Int32
			leader := readinessHTTPServer(t, func(w http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				if request.Method != http.MethodGet || request.URL.RequestURI() != "/readyz" {
					t.Errorf("unexpected leader request: %s %s", request.Method, request.URL.RequestURI())
				}
				w.WriteHeader(status)
			})
			serverURL := startDiagnosticAPIServer(t, nil, readinessElector(t, "standby", leader))
			response, err := http.Get(serverURL + "/readyz")
			require.NoError(t, err)
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			if status == http.StatusOK {
				require.Equal(t, http.StatusOK, response.StatusCode)
				require.Equal(t, "HA mode is enabled and waiting for acquiring the lock.\n", string(body))
			} else {
				require.Equal(t, http.StatusInternalServerError, response.StatusCode)
				require.Equal(t, "HA mode is enabled but the leader's status response code isn't OK\n", string(body))
			}
			require.EqualValues(t, 1, requests.Load())
		})
	}
}

func TestLeaderReadinessFollowsRedirect(t *testing.T) {
	for _, scheme := range []corev1.URIScheme{corev1.URISchemeHTTP, corev1.URISchemeHTTPS} {
		for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
			t.Run(strings.ToLower(string(scheme))+"/"+http.StatusText(status), func(t *testing.T) {
				var followed atomic.Bool
				mux := http.NewServeMux()
				mux.Handle("/readyz", http.RedirectHandler("/status", http.StatusFound))
				mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
					followed.Store(true)
					w.WriteHeader(status)
				})

				server := httptest.NewUnstartedServer(mux)
				var leaderTLS *tls.Config
				if scheme == corev1.URISchemeHTTPS {
					server.StartTLS()
					leaderTLS = server.Client().Transport.(*http.Transport).TLSClientConfig
				} else {
					server.Start()
				}
				t.Cleanup(server.Close)

				host, port, err := net.SplitHostPort(server.Listener.Addr().String())
				require.NoError(t, err)
				setReadinessPort(t, port)
				op := &AddonOperator{ctx: t.Context(), LeaderElector: readinessElector(t, "standby", host)}
				response := getReadiness(t.Context(), op.readinessHandler(leaderTLS))
				require.True(t, followed.Load())
				if status == http.StatusOK {
					require.Equal(t, http.StatusOK, response.Code)
				} else {
					require.Equal(t, http.StatusInternalServerError, response.Code)
				}
			})
		}
	}
}

func TestLeaderReadinessBypassesProxy(t *testing.T) {
	// ProxyFromEnvironment caches its settings on first use in a process.
	if os.Getenv("ADDON_TEST_LEADER_PROXY") == "1" {
		// An unspecified address on port zero needs no DNS and is outside the implicit loopback proxy bypass.
		setReadinessPort(t, "0")
		op := &AddonOperator{ctx: t.Context(), LeaderElector: readinessElector(t, "standby", "0.0.0.0")}
		for _, leaderTLS := range []*tls.Config{nil, {MinVersion: tls.VersionTLS12}} {
			response := getReadiness(t.Context(), op.readinessHandler(leaderTLS))
			require.Equal(t, http.StatusInternalServerError, response.Code)
		}
		return
	}
	var proxied atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxied.Store(true) }))
	defer proxy.Close()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLeaderReadinessBypassesProxy$")
	cmd.Env = append(os.Environ(), "ADDON_TEST_LEADER_PROXY=1", "HTTP_PROXY="+proxy.URL, "HTTPS_PROXY="+proxy.URL, "NO_PROXY=", "no_proxy=")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.False(t, proxied.Load())
}

func TestLeaderReadinessTLS(t *testing.T) {
	const serverName = "operator.test"
	certPEM, keyPEM, err := cert.GenerateSelfSignedCertKey(serverName, nil, nil)
	require.NoError(t, err)
	keyPair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	_, caPEM := pem.Decode(certPEM)
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(caFile, caPEM, 0o600))

	var requests atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.RequestURI() != "/readyz" || r.Method != http.MethodGet {
			t.Errorf("unexpected readiness probe: %s %s", r.Method, r.URL.RequestURI())
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || len(r.TLS.PeerCertificates) != 0 {
			t.Error("expected an anonymous readiness probe")
		}
		w.WriteHeader(http.StatusOK)
	}))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequestClientCert, Certificates: []tls.Certificate{keyPair}}
	server.StartTLS()
	t.Cleanup(server.Close)
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	require.Error(t, server.Certificate().VerifyHostname(host))

	setReadinessPort(t, port)
	elector := readinessElector(t, "standby", host)
	op := &AddonOperator{ctx: t.Context(), LeaderElector: elector}
	plain := getReadiness(t.Context(), op.readinessHandler(nil))
	require.Equal(t, http.StatusInternalServerError, plain.Code, "a TLS listener does not answer plain HTTP")

	standby := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(standby.Close)
	cfg := testProtectionConfig(t, standby.TLS.Certificates[0])
	for _, tc := range []struct {
		name, caFile, serverName string
		status                   int
	}{
		{"trusted issuer and service name", caFile, serverName, http.StatusOK},
		{"wrong issuer", cfg.CertFile, serverName, http.StatusInternalServerError},
		{"wrong service name", caFile, "other.test", http.StatusInternalServerError},
		{"use lease hostname", caFile, "", http.StatusInternalServerError},
		{"use system roots", "", serverName, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serverURL := startDiagnosticAPIServer(t, &cfg, elector, WithLeaderReadinessTLS(tc.caFile, tc.serverName))
			response, err := standby.Client().Get(serverURL + "/readyz")
			require.NoError(t, err)
			defer response.Body.Close()
			_, err = io.Copy(io.Discard, response.Body)
			require.NoError(t, err)
			require.Equal(t, tc.status, response.StatusCode)
		})
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	roots, err := cert.NewPool(caFile)
	require.NoError(t, err)
	canceled := getReadiness(ctx, op.readinessHandler(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: serverName}))
	require.Equal(t, http.StatusInternalServerError, canceled.Code)
	require.EqualValues(t, 1, requests.Load())
}

func TestReadinessWithoutLeader(t *testing.T) {
	op := &AddonOperator{ctx: t.Context(), LeaderElector: readinessElector(t, "standby", ""), Logger: log.NewNop()}
	response := getReadiness(t.Context(), op.readinessHandler(nil))
	require.Equal(t, http.StatusInternalServerError, response.Code)
	require.Equal(t, "HA mode is enabled but no leader is elected\n", response.Body.String())
}

func TestReadinessLocalConverge(t *testing.T) {
	for _, mode := range []string{"non-HA", "leader"} {
		t.Run(mode, func(t *testing.T) {
			for _, phase := range []converge.FirstConvergePhase{converge.FirstStarted, converge.FirstDone} {
				op := &AddonOperator{ctx: t.Context(), ConvergeState: converge.NewConvergeState(), Logger: log.NewNop()}
				op.ConvergeState.SetFirstRunPhase(phase)
				if mode == "leader" {
					op.LeaderElector = readinessElector(t, "self", "self")
				}
				response := getReadiness(t.Context(), op.readinessHandler(nil))
				if phase == converge.FirstDone {
					require.Equal(t, http.StatusOK, response.Code)
					require.Equal(t, "Startup converge done.\n", response.Body.String())
				} else {
					require.Equal(t, http.StatusInternalServerError, response.Code)
					require.Equal(t, "Startup converge in progress\n", response.Body.String())
				}
			}
		})
	}
}

func getReadiness(ctx context.Context, handler http.HandlerFunc) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodGet, "/readyz", nil))
	return response
}

func readinessHTTPServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	setReadinessPort(t, port)
	return host
}

func setReadinessPort(t *testing.T, port string) {
	t.Helper()
	originalPort := app.ListenPort
	app.ListenPort = port
	t.Cleanup(func() { app.ListenPort = originalPort })
}

func readinessElector(t *testing.T, identity, leader string) *leaderelection.LeaderElector {
	t.Helper()
	leaseDuration := int32(60)
	renewTime := metav1.NewMicroTime(time.Now())
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: "readiness", Namespace: "default"},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity: &leader, LeaseDurationSeconds: &leaseDuration, RenewTime: &renewTime,
		},
	}
	client := fake.NewSimpleClientset(lease)
	observed := make(chan struct{}, 1)
	elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock: &resourcelock.LeaseLock{
			LeaseMeta: lease.ObjectMeta,
			Client:    client.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{
				Identity: identity,
			},
		},
		LeaseDuration: time.Minute,
		RenewDeadline: 30 * time.Second,
		RetryPeriod:   time.Second,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(context.Context) {},
			OnStoppedLeading: func() {},
			OnNewLeader:      func(string) { observed <- struct{}{} },
		},
	})
	require.NoError(t, err)
	if leader == "" {
		return elector
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		elector.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("leader elector did not stop")
		}
	})
	select {
	case <-observed:
	case <-time.After(5 * time.Second):
		t.Fatal("leader elector did not observe the lease holder")
	}
	return elector
}
