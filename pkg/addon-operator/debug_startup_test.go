package addon_operator

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"

	"github.com/flant/addon-operator/pkg/app"
	"github.com/flant/shell-operator/pkg/debug"
)

func TestDebugStartup(t *testing.T) {
	t.Setenv("FLANT_KUBE_CLIENT_IN_MEMORY_DISCOVERY_CACHE", "true")
	kubeconfig := diagnosticKubeconfig(t)
	dir := t.TempDir()
	tlsServer := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(tlsServer.Close)
	protection := testProtectionConfig(t, tlsServer.TLS.Certificates[0])

	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)

			addr := listener.Addr().String()
			require.NoError(t, listener.Close())

			cfg := app.NewConfig()
			cfg.Kube.Config = kubeconfig
			cfg.App.ListenAddress, cfg.App.ListenPort = "127.0.0.1", "0"
			cfg.Debug.HTTPServerAddr = addr
			cfg.Debug.UnixSocket = filepath.Join(dir, scheme)
			op, _ := setupTestAddonOperator(t, "startup_tasks", WithConfig(cfg))
			require.NotNil(t, op.DebugServer)
			op.DebugServer.Router.Get("/custom", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "custom")
			})

			var configRead atomic.Bool

			op.KubeClient().Interface.(*fake.Clientset).PrependReactor("get", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
				if !configRead.Swap(true) {
					_, err := os.Stat(cfg.Debug.UnixSocket)
					assert.ErrorIs(t, err, os.ErrNotExist, "debug socket must stay closed during module initialization")
				}

				return false, nil, nil
			})

			client := http.DefaultClient
			wantTCPStatus := http.StatusOK

			if scheme == "https" {
				op.KubeClient().WithRestConfig(&rest.Config{Host: reviewServer(t).URL})
				require.NoError(t, op.StartProtectedAPIServer(protection))

				client = tlsServer.Client()
				wantTCPStatus = http.StatusUnauthorized
			} else {
				op.StartAPIServer()
			}

			require.NoError(t, op.Start(t.Context()))
			require.True(t, configRead.Load(), "operator must load its initial module configuration")
			t.Cleanup(func() {
				op.Stop()

				_, err := os.Stat(cfg.Debug.UnixSocket)
				require.ErrorIs(t, err, os.ErrNotExist)

				listener, err := net.Listen("tcp", addr)
				require.NoError(t, err)
				require.NoError(t, listener.Close())
			})

			socket, err := debug.NewClient(cfg.Debug.UnixSocket)
			require.NoError(t, err)
			t.Cleanup(socket.Close)
			body, err := socket.Get("http://debug/custom")
			require.NoError(t, err)
			require.Equal(t, "custom", string(body))
			body, err = socket.Get("http://debug/")
			require.NoError(t, err)
			require.Equal(t, "debug endpoint is alive", string(body))
			body, err = socket.Get("http://debug/global/list.json")
			require.NoError(t, err)
			require.Contains(t, string(body), "hook01_startup_20_kube.sh")

			require.Eventually(t, func() bool {
				resp, err := client.Get(scheme + "://" + addr + "/custom")
				if err != nil {
					return false
				}
				defer resp.Body.Close()

				return resp.StatusCode == wantTCPStatus
			}, 5*time.Second, 10*time.Millisecond)
		})
	}
}

func TestDebugStartRetry(t *testing.T) {
	t.Setenv("FLANT_KUBE_CLIENT_IN_MEMORY_DISCOVERY_CACHE", "true")

	socketDir := filepath.Join(t.TempDir(), "d")
	require.NoError(t, os.WriteFile(socketDir, nil, 0o600))

	cfg := app.NewConfig()
	cfg.Kube.Config = diagnosticKubeconfig(t)
	cfg.Debug.UnixSocket = filepath.Join(socketDir, "s")
	op, _ := setupTestAddonOperator(t, "startup_tasks", WithConfig(cfg))
	err := op.Start(t.Context())
	require.ErrorContains(t, err, "start debug server")
	require.ErrorContains(t, err, socketDir)

	require.NoError(t, os.Remove(socketDir))
	require.NoError(t, op.Start(t.Context()))
	t.Cleanup(op.Stop)

	client, err := debug.NewClient(cfg.Debug.UnixSocket)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	body, err := client.Get("http://debug/global/list.json")
	require.NoError(t, err)
	require.Contains(t, string(body), "hook01_startup_20_kube.sh")
}
