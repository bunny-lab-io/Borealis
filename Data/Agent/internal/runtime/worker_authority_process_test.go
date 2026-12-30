//go:build borealis_c2

package agentruntime

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	agentconfig "github.com/bunny-lab-io/borealis/go-agent/internal/config"
	"github.com/bunny-lab-io/borealis/go-agent/internal/transport"
)

// The isolated Python fixture owns the private loopback server and synthetic
// JWT. No Agent runtime, external endpoint, shell or real commands are started.
func TestProtectedWorkerLoopbackProcess(t *testing.T) {
	if os.Getenv("BOREALIS_TEST_WORKER_WSS") != "1" {
		t.Skip("cross-process harness only")
	}
	in := bufio.NewScanner(os.Stdin)
	var f struct {
		Port                         int
		CA, Token, AgentID, Hostname string
	}
	if !in.Scan() || json.Unmarshal(in.Bytes(), &f) != nil || f.Port < 1 || f.Port > 65535 {
		t.Fatal("invalid local fixture")
	}
	ca := x509.NewCertPool()
	if !ca.AppendCertsFromPEM([]byte(f.CA)) {
		t.Fatal("invalid local CA")
	}
	client := transport.NewClient("https://127.0.0.1:"+strconv.Itoa(f.Port), map[string]string{"Authorization": "Bearer " + f.Token},
		transport.WithTLSConfig(&tls.Config{RootCAs: ca, MinVersion: tls.VersionTLS12}))
	conn := workerOperationTestConnection(t, "agent.json", client, &workerOperationOutbox{pending: map[string]workerOperationTerminal{}, logger: log.New(io.Discard, "", 0)})
	defer conn.close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var registered atomic.Bool
	conn.currentRoute = func() bool { return registered.Load() && ctx.Err() == nil }
	route := agentconfig.RemoteOpsSection{RequireWorkerRouteAck: true, SiteID: 7, RouteGeneration: 1, WorkerGUID: workerTestRoute.WorkerGUID}
	client.OnConnected(func(ctx context.Context) error {
		auth := map[string]any{"agent_id": f.AgentID, "hostname": f.Hostname, "service_mode": "system", "route_generation": 1, "worker_authority_version": 1}
		conn.addRegistrationCapabilities(auth)
		for _, ok := range []bool{false, true} {
			auth["confirm_route"] = ok
			ack, err := client.EmitWithAck(ctx, "connect_agent", auth, 3*time.Second)
			if err != nil {
				return err
			}
			routeProof, err := workerIdentity(ack, route, workerTestRoute.agent)
			if err != nil {
				return err
			}
			if !ok {
				conn.identity = routeProof
			} else if conn.identity != routeProof {
				return errWorkerOperation
			}
		}
		registered.Store(true)
		conn.replay(ctx)
		fmt.Println("registered")
		return nil
	})
	event := "process_management_request"
	guarded := conn.synchronous(event, func(context.Context, any) (any, error) {
		fmt.Println("effect")
		return map[string]any{"ok": true}, nil
	}, nil)
	client.On(event, func(ctx context.Context, payload any) (any, error) {
		r, err := guarded(ctx, payload)
		fmt.Println("returned")
		return r, err
	})
	client.On("worker_operation_bind", func(ctx context.Context, payload any) (any, error) {
		packet, _ := payload.(map[string]any)
		finish, err := conn.bindShell(ctx, packet)
		if err != nil {
			return nil, err
		}
		fmt.Println("bound")
		for in.Scan() {
			switch in.Text() {
			case "input":
				fmt.Println("input", conn.checkShellInput(ctx, packet))
			case "end":
				finish(nil)
				fmt.Println("finished")
				cancel()
				return nil, nil
			default:
				return nil, errWorkerOperation
			}
		}
		return nil, errWorkerOperation
	})
	if os.Getenv("BOREALIS_TEST_WORKER_SESSION") == "" {
		go func() {
			if in.Scan() && in.Text() == "end" {
				cancel()
			}
		}()
	}
	if err := client.Connect(ctx); err != nil && ctx.Err() == nil {
		t.Fatal("loopback connect failed")
	}
	if ctx.Err() != context.Canceled {
		t.Fatal("did not finish loopback scenario")
	}
}
