package addon_operator

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/flant/addon-operator/pkg/addon-operator/converge"
	"github.com/flant/addon-operator/pkg/app"
	"github.com/flant/shell-operator/pkg/api"
	"github.com/flant/shell-operator/pkg/task/queue"
)

func (op *AddonOperator) registerAPIRoutes(apiScheme corev1.URIScheme) {
	leaderProbe := httpLeaderProbe
	if apiScheme == corev1.URISchemeHTTPS {
		leaderProbe = httpsLeaderProbe
	}

	server := op.engine.APIServer
	server.RegisterRoute(http.MethodGet, "/readyz", func(w http.ResponseWriter, r *http.Request) {
		op.handleReadinessCheck(w, r, leaderProbe)
	})

	server.RegisterRoute(http.MethodGet, "/healthz", op.handleHealthCheck)
	server.RegisterProtectedRoute(api.AccessDebug, http.MethodGet, "/", op.handleRootPage)
	server.RegisterProtectedRoute(api.AccessDebug, http.MethodGet, "/status/converge", op.handleConvergeStatus)
}

// handleReadinessCheck responds with the readiness state of the operator
func (op *AddonOperator) handleReadinessCheck(w http.ResponseWriter, req *http.Request, leaderProbe leaderReadinessProbe) {
	if op.LeaderElector == nil || op.LeaderElector.IsLeader() {
		op.reportStartupConvergeStatus(w)
		return
	}

	op.checkLeaderReadiness(req.Context(), w, leaderProbe)
}

// reportStartupConvergeStatus writes the convergence status to the response
func (op *AddonOperator) reportStartupConvergeStatus(w http.ResponseWriter) {
	if op.IsStartupConvergeDone() {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Startup converge done.\n"))
	} else {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("Startup converge in progress\n"))
	}
}

// checkLeaderReadiness queries the leader instance to determine overall readiness.
func (op *AddonOperator) checkLeaderReadiness(ctx context.Context, w http.ResponseWriter, leaderProbe leaderReadinessProbe) {
	leader := op.LeaderElector.GetLeader()
	if leader == "" {
		http.Error(w, "HA mode is enabled but no leader is elected", http.StatusInternalServerError)
		return
	}

	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	if err := leaderProbe.check(ctx, leader, app.ListenPort); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("HA mode is enabled and waiting for acquiring the lock.\n"))
}

// leaderReadinessProbe sends an anonymous GET /readyz to an operator replica.
// It bypasses proxies, follows redirects and requires a final HTTP 200.
type leaderReadinessProbe struct {
	scheme string
	client *http.Client
}

var (
	httpLeaderProbe  = leaderReadinessProbe{scheme: "http", client: &http.Client{Transport: &http.Transport{}}}
	httpsLeaderProbe = leaderReadinessProbe{scheme: "https", client: &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // the public /readyz needs no proof of who serves it
	}}}
)

// check probes the replica that listens on host and port.
func (p leaderReadinessProbe) check(ctx context.Context, host, port string) error {
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}

	target := url.URL{Scheme: p.scheme, Host: net.JoinHostPort(host, port), Path: "/readyz"}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return errors.New("HA mode is enabled but couldn't craft a request to the leader")
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return errors.New("HA mode is enabled but couldn't send a request to the leader")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return errors.New("HA mode is enabled but the leader's status response code isn't OK")
	}

	return nil
}

// handleRootPage serves the main HTML page with links to all available endpoints
func (op *AddonOperator) handleRootPage(writer http.ResponseWriter, _ *http.Request) {
	_, _ = fmt.Fprint(writer, `<html>
	<head><title>Addon-operator</title></head>
	<body>
	<h1>Addon-operator</h1>
	<p>Download a <a href="debug/pprof/">runtime profile</a> and inspect the saved file:</p>
	<pre>go tool pprof profile.pprof</pre>
	<p>
	  <a href="discovery">show all possible routes</a>
	  <a href="metrics">prometheus metrics for built-in parameters</a>
	  <a href="metrics/hooks">prometheus metrics for user hooks</a>
	  <a href="healthz">health url</a>
	  <a href="readyz">ready url</a>
	</p>
	<p>Routes in discovery are listed without a reverse-proxy prefix.</p>
	</body>
	</html>`)
}

// handleHealthCheck responds with 200 OK for health probes
func (op *AddonOperator) handleHealthCheck(writer http.ResponseWriter, _ *http.Request) {
	writer.WriteHeader(http.StatusOK)
}

// handleConvergeStatus reports the current convergence state
func (op *AddonOperator) handleConvergeStatus(writer http.ResponseWriter, request *http.Request) {
	convergeTasks := ConvergeTasksInQueue(op.engine.TaskQueues.GetByName(queue.MainQueueName))

	if request.URL.Query().Get("output") == "json" {
		writer.Header().Set("Content-Type", "application/json")

		response := generateConvergeJSON(op.ConvergeState.GetFirstRunPhase(), convergeTasks)
		_ = json.NewEncoder(writer).Encode(response)

		return
	}

	statusLines := generateConvergeStatusLines(op.ConvergeState.GetFirstRunPhase(), convergeTasks)
	_, _ = writer.Write([]byte(strings.Join(statusLines, "\n") + "\n"))
}

type status struct {
	ConvergeInProgress        int  `json:"CONVERGE_IN_PROGRESS"`
	ConvergeWaitTask          bool `json:"CONVERGE_WAIT_TASK"`
	StartupConvergeDone       bool `json:"STARTUP_CONVERGE_DONE"`
	StartupConvergeInProgress int  `json:"STARTUP_CONVERGE_IN_PROGRESS"`
	StartupConvergeNotStarted bool `json:"STARTUP_CONVERGE_NOT_STARTED"`
}

func generateConvergeJSON(phase converge.FirstConvergePhase, convergeTasks int) status {
	response := status{}

	switch phase {
	case converge.FirstNotStarted:
		response.StartupConvergeNotStarted = true
	case converge.FirstStarted:
		if convergeTasks > 0 {
			response.StartupConvergeInProgress = convergeTasks
		} else {
			response.StartupConvergeDone = true
		}
	case converge.FirstDone:
		response.StartupConvergeDone = true
		if convergeTasks > 0 {
			response.ConvergeInProgress = convergeTasks
		} else {
			response.ConvergeWaitTask = true
		}
	}

	return response
}

// generateConvergeStatusLines creates status messages based on the current convergence state
func generateConvergeStatusLines(phase converge.FirstConvergePhase, convergeTasks int) []string {
	statusLines := make([]string, 0)

	switch phase {
	case converge.FirstNotStarted:
		statusLines = append(statusLines, "STARTUP_CONVERGE_NOT_STARTED")
	case converge.FirstStarted:
		if convergeTasks > 0 {
			statusLines = append(statusLines, fmt.Sprintf("STARTUP_CONVERGE_IN_PROGRESS: %d tasks", convergeTasks))
		} else {
			statusLines = append(statusLines, "STARTUP_CONVERGE_DONE")
		}
	case converge.FirstDone:
		statusLines = append(statusLines, "STARTUP_CONVERGE_DONE")
		if convergeTasks > 0 {
			statusLines = append(statusLines, fmt.Sprintf("CONVERGE_IN_PROGRESS: %d tasks", convergeTasks))
		} else {
			statusLines = append(statusLines, "CONVERGE_WAIT_TASK")
		}
	}

	return statusLines
}
