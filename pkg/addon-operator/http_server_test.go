package addon_operator

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/deckhouse/deckhouse/pkg/log"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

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
			op := &AddonOperator{LeaderElector: readinessElector(t, "standby", leader), Logger: log.NewNop()}
			response := httptest.NewRecorder()
			op.handleReadinessCheck(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if status == http.StatusOK {
				require.Equal(t, http.StatusOK, response.Code)
				require.Equal(t, "HA mode is enabled and waiting for acquiring the lock.\n", response.Body.String())
			} else {
				require.Equal(t, http.StatusInternalServerError, response.Code)
				require.Equal(t, "HA mode is enabled but the leader's status response code isn't OK\n", response.Body.String())
			}
			require.EqualValues(t, 1, requests.Load())
		})
	}
}

func TestLeaderReadinessFollowsRedirect(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
			t.Run(scheme+"/"+http.StatusText(status), func(t *testing.T) {
				var followed atomic.Bool
				mux := http.NewServeMux()
				mux.Handle("/readyz", http.RedirectHandler("/status", http.StatusFound))
				mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
					followed.Store(true)
					w.WriteHeader(status)
				})

				server := httptest.NewUnstartedServer(mux)
				probe := NewReadinessProbe()
				if scheme == "https" {
					server.StartTLS()
					probe = NewTLSReadinessProbe(serverRoots(server), "")
				} else {
					server.Start()
				}
				t.Cleanup(server.Close)

				host, port, err := net.SplitHostPort(server.Listener.Addr().String())
				require.NoError(t, err)
				err = probe.Check(t.Context(), host, port)
				require.True(t, followed.Load())
				if status == http.StatusOK {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			})
		}
	}
}

func TestLeaderReadinessBypassesProxy(t *testing.T) {
	// ProxyFromEnvironment caches its settings on first use in a process.
	if os.Getenv("ADDON_TEST_LEADER_PROXY") == "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		require.Error(t, NewReadinessProbe().Check(ctx, "leader.invalid", "4222"))
		require.Error(t, NewTLSReadinessProbe(nil, "").Check(ctx, "leader.invalid", "4222"))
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
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequestClientCert}
	server.StartTLS()
	t.Cleanup(server.Close)
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	previousPort := app.ListenPort
	app.ListenPort = port
	t.Cleanup(func() { app.ListenPort = previousPort })
	// The leader is addressed by a name that its certificate does not list.
	const host, certificateName = "localhost", "example.com"
	require.Error(t, server.Certificate().VerifyHostname(host))
	require.NoError(t, server.Certificate().VerifyHostname(certificateName))
	roots := serverRoots(server)

	op := &AddonOperator{}
	op.SetHTTPListeners(server.TLS, nil, nil)
	require.Error(t, op.probeLeaderReadiness(t.Context(), host), "the system roots must not trust the leader")
	op.SetLeaderReadinessTLS(roots, certificateName)
	require.NoError(t, op.probeLeaderReadiness(t.Context(), host))

	require.Error(t, NewTLSReadinessProbe(roots, "").Check(t.Context(), host, port), "the certificate does not list the host")
	require.Error(t, NewTLSReadinessProbe(roots, "other.invalid").Check(t.Context(), host, port))
	require.Error(t, NewTLSReadinessProbe(x509.NewCertPool(), certificateName).Check(t.Context(), host, port))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Error(t, NewTLSReadinessProbe(roots, certificateName).Check(ctx, host, port))
	require.EqualValues(t, 1, requests.Load())
}

func serverRoots(server *httptest.Server) *x509.CertPool {
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())

	return roots
}

func TestReadinessWithoutLeader(t *testing.T) {
	op := &AddonOperator{LeaderElector: readinessElector(t, "standby", ""), Logger: log.NewNop()}
	response := httptest.NewRecorder()
	op.handleReadinessCheck(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	require.Equal(t, http.StatusInternalServerError, response.Code)
	require.Equal(t, "HA mode is enabled but no leader is elected\n", response.Body.String())
}

func TestReadinessLocalConverge(t *testing.T) {
	for _, mode := range []string{"non-HA", "leader"} {
		t.Run(mode, func(t *testing.T) {
			for _, phase := range []converge.FirstConvergePhase{converge.FirstStarted, converge.FirstDone} {
				op := &AddonOperator{ConvergeState: converge.NewConvergeState(), Logger: log.NewNop()}
				op.ConvergeState.SetFirstRunPhase(phase)
				if mode == "leader" {
					op.LeaderElector = readinessElector(t, "self", "self")
				}
				response := httptest.NewRecorder()
				op.handleReadinessCheck(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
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

func readinessHTTPServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	originalPort := app.ListenPort
	app.ListenPort = port
	t.Cleanup(func() { app.ListenPort = originalPort })
	return host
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
