package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/engineidentity"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var errPreparedAdmission = errors.New("prepared admission identity guard failed; retain operation for reconciliation")
var errPreparedAdmissionManifest = errors.New("prepared admission could not verify the published runtime image manifest against the activation receipt")

var errPreparedHealthWindow = errors.New("prepared admission health read window closed")

// Bind a negative reply to the exact private request. Generic manager errors,
// partial replies and lost acknowledgements never select the retry path.
func preparedHealthWindowMessage(request clusterbootstrap.PreparedAdmissionRequest) string {
	return errPreparedHealthWindow.Error() + ": " + request.SHA256()
}

type preparedAdmissionCheckKey struct{}

// Only the prepared admission context opts into checks at existing child-command
// boundaries. The caller retains all custody until synchronous execution exits.
func checkPreparedAdmissionCommand(ctx context.Context) error {
	if check, ok := ctx.Value(preparedAdmissionCheckKey{}).(func(context.Context) error); ok {
		return check(ctx)
	}
	return nil
}

func parsePreparedAdmissionParams(params map[string]any) (clusterbootstrap.PreparedAdmissionRequest, error) {
	payload, ok := params["payload"].(string)
	if !ok || len(params) != 1 {
		return clusterbootstrap.PreparedAdmissionRequest{}, errPreparedAdmission
	}
	return clusterbootstrap.DecodePreparedAdmissionRequest(payload)
}

func preparedAdmissionStartValid(now time.Time, request clusterbootstrap.PreparedAdmissionRequest) bool {
	return request.StartBefore > now.Unix() && request.StartBefore <= now.Add(5*time.Minute).Unix()
}

func (m *manager) preparedAdmission(ctx context.Context, params map[string]any) (result map[string]any, resultErr error) {
	request, err := parsePreparedAdmissionParams(params)
	now := time.Now()
	if err != nil || m == nil || m.nodeName != request.Expected.Target.Hostname || os.Geteuid() != 0 || os.Getegid() != 0 {
		return nil, errPreparedAdmission
	}
	if !preparedAdmissionStartValid(now, request) {
		if ctx.Err() == nil && request.Action == "InspectHealth" && request.StartBefore > 0 && now.Unix() >= request.StartBefore {
			return nil, errors.New(preparedHealthWindowMessage(request))
		}
		return nil, errPreparedAdmission
	}
	ctx, cancel := context.WithTimeout(ctx, nodeManagerActionTimeout(request.Action))
	defer cancel()
	root, err := os.OpenRoot("/")
	if err != nil {
		return nil, errPreparedAdmission
	}
	defer func() {
		if root.Close() != nil || ctx.Err() != nil {
			result, resultErr = nil, errPreparedAdmission
		}
	}()
	run := func() error {
		return clusterbootstrap.WithPreparedAdmissionJournal(ctx, bootstrapMutationRoot, request, func(journalCheck func(context.Context) error) error {
			return withPreparedAdmissionNative(ctx, root, identityRuntimeRoot, request, bootstrapJoinedHostCheck(request.Expected, journalCheck), func(ctx context.Context) (*bootstrapMembershipListenerScope, error) {
				kubelet, err := sourceKubelet(ctx)
				if err != nil {
					return nil, errPreparedAdmission
				}
				return captureBootstrapMembershipListener(ctx, kubelet, clusterbootstrap.MembershipListenerProofVersion)
			}, newBootstrapJoinedNodeClient, func(ctx context.Context) error {
				if request.Action == "ReconcilePreparedAdmissionStopped" {
					return nil
				}
				params := map[string]any{}
				switch request.Action {
				case "RedeployRevision", "PromoteCandidate":
					if m.repoRoot != defaultRepoRoot || request.Receipt.VerifyRuntimeManifest(ctx, root) != nil {
						return errPreparedAdmissionManifest
					}
					if request.Action == "RedeployRevision" {
						_, err := m.redeployRevision(ctx, request.Expected.Source.SourceSHA, "", &request)
						return err
					}
					if clusterbootstrap.PrivateInitialization {
						// The ordinary promotion copies a mutable candidate and
						// refreshes a generic Deployment. Neither is authoritative
						// on a new permanent peer.
						return errPreparedAdmission
					}
					params["target_sha"] = request.Expected.Source.SourceSHA
				case "RunK3sProbeConformance":
					params["k3s_version"] = request.Expected.K3sVersion
				case "EnterApplicationDrain":
					params["reason"] = "prepared admission activation containment"
				}
				started := time.Now()
				_, err := m.execute(ctx, actionRequest{Verb: request.Action, Params: params})
				status, check := "completed", "action"
				var health *healthInspectionError
				if errors.As(err, &health) {
					check = health.check
				}
				if err != nil {
					status = "failed"
				}
				t := request.Expected.Target
				log.Printf("prepared admission operation=%s target=%s attempt=%d generation=%d action=%s status=%s check=%s elapsed_ms=%d", t.OperationID, t.TargetID, t.OperationAttempt, t.Generation, request.Action, status, check, time.Since(started).Milliseconds())
				return err
			})
		})
	}
	if request.Action == "ReconcilePreparedAdmissionStopped" {
		err = reconcilePreparedAdmissionStopped(ctx, request.StartBefore, run)
	} else {
		err = run()
	}
	if err == errPreparedHealthWindow && request.Action == "InspectHealth" && ctx.Err() == nil {
		return nil, errors.New(preparedHealthWindowMessage(request))
	}
	if errors.Is(err, errPreparedAdmissionManifest) {
		return nil, errPreparedAdmissionManifest
	}
	if err != nil {
		return nil, errPreparedAdmission
	}
	return map[string]any{"version": 1, "request_sha256": request.SHA256()}, nil
}

func reconcilePreparedAdmissionStopped(ctx context.Context, startBefore int64, observe func() error) error {
	ctx, cancel := context.WithDeadline(ctx, time.Unix(startBefore, 0))
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := observe(); !errors.Is(err, clusterbootstrap.ErrMutationBusy) {
			return err
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// Fixed paths in production; disposable roots and transport seams in tests.
// Identity consumer blocks recovery while actions create/start consumers. The
// retained K3s PID/executable/listener and exact Node reads prevent a name-only
// replacement from receiving a command. This supplies no controller authority.
func withPreparedAdmissionNative(ctx context.Context, root *os.Root, identityPath string, request clusterbootstrap.PreparedAdmissionRequest,
	hostCheck func(context.Context) error, listenerFor func(context.Context) (*bootstrapMembershipListenerScope, error), clientFor func(*tls.Config) *http.Client,
	action func(context.Context) error) (resultErr error) {
	if ctx.Err() != nil || root == nil || request.Validate() != nil || hostCheck == nil || listenerFor == nil || clientFor == nil || action == nil || hostCheck(ctx) != nil {
		return errPreparedAdmission
	}
	encoded, err := clusterbootstrap.EncodePreparedAdmissionRequest(request)
	if err != nil {
		return errPreparedAdmission
	}
	request, err = clusterbootstrap.DecodePreparedAdmissionRequest(encoded)
	if err != nil {
		return errPreparedAdmission
	}
	consumer, err := engineidentity.AcquireConsumer(identityPath)
	if err != nil {
		return errPreparedAdmission
	}
	defer func() {
		if consumer.Close() != nil || ctx.Err() != nil {
			resultErr = errPreparedAdmission
		}
	}()
	identityCheck := func(current context.Context) error {
		if ctx.Err() != nil || current.Err() != nil || hostCheck(current) != nil {
			return errPreparedAdmission
		}
		material, err := consumer.Load()
		if err != nil || material.Digest() != request.Receipt.Steps[3].ResultSHA256 {
			return errPreparedAdmission
		}
		return nil
	}
	if identityCheck(ctx) != nil {
		return errPreparedAdmission
	}
	listener, err := listenerFor(ctx)
	if listener != nil && listener.close != nil {
		defer func() {
			if listener.close() != nil || ctx.Err() != nil {
				resultErr = errPreparedAdmission
			}
		}()
	}
	if err != nil || listener == nil || listener.check == nil || listener.close == nil || listener.proofVersion != clusterbootstrap.MembershipListenerProofVersion {
		return errPreparedAdmission
	}
	check := func(current context.Context) error {
		if identityCheck(current) != nil || listener.check(current) != nil {
			return errPreparedAdmission
		}
		return nil
	}
	// The common file-custody scope deliberately masks callback errors.
	// Preserve only an explicit deadline rejection of this read-only proof.
	expired := false
	err = withBootstrapK3sObservationFiles(ctx, root, request.Expected.Target.Hostname, true, check, func(files []bootstrapHostFile, refresh func(context.Context) error, memberName string) error {
		if memberName != request.Receipt.MemberName {
			return errPreparedAdmission
		}
		pair, err := tls.X509KeyPair(files[1].data, files[2].data)
		if err != nil || len(pair.Certificate) == 0 {
			return errPreparedAdmission
		}
		leaf, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil || leaf.Subject.CommonName != "system:node:"+request.Expected.Target.Hostname || len(leaf.Subject.Organization) != 1 || leaf.Subject.Organization[0] != "system:nodes" {
			return errPreparedAdmission
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(files[0].data) {
			return errPreparedAdmission
		}
		config := &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
		defer func() { pair.PrivateKey = nil; config.Certificates = nil; config.RootCAs = nil }()
		client := clientFor(config)
		if client == nil {
			return errPreparedAdmission
		}
		defer client.CloseIdleConnections()
		closed, failed := false, false
		var mu sync.Mutex
		windowExpired, actionFailed := false, false
		defer func() {
			mu.Lock()
			closed = true
			expired = windowExpired && !actionFailed
			mu.Unlock()
			if expired && refresh(ctx) != nil {
				expired = false
			}
		}()
		// Allow at most four extra authenticated Node reads across the whole
		// health action. Never retry a command, a mutation, or a failed proof.
		retries := 0
		purpose := sourceHTTPStrict
		if request.Action == "InspectHealth" {
			purpose = sourceHTTPAdmissionHealth
		}
		prove := func(current context.Context) error {
			mu.Lock()
			defer mu.Unlock()
			if closed || failed {
				return errPreparedAdmission
			}
			started := time.Now()
			report := func(check, status string) {
				t := request.Expected.Target
				log.Printf("prepared admission operation=%s target=%s attempt=%d generation=%d action=%s check=%s status=%s extra_reads=%d elapsed_ms=%d", t.OperationID, t.TargetID, t.OperationAttempt, t.Generation, request.Action, check, status, retries, time.Since(started).Milliseconds())
			}
			reject := func(check string) error {
				failed = true
				windowExpired = check == "node_read_window_closed" && request.Action == "InspectHealth" && time.Now().Unix() >= request.StartBefore
				report(check, "failed")
				return errPreparedAdmission
			}
			for {
				if current.Err() != nil || ctx.Err() != nil {
					return reject("context_closed")
				}
				if purpose == sourceHTTPAdmissionHealth && !preparedAdmissionStartValid(time.Now(), request) {
					return reject("node_read_window_closed")
				}
				if refresh(current) != nil {
					return reject("native_custody_before_node")
				}
				raw, err := sourceNetworkReadGET(current, client, "https://127.0.0.1:6443", "/api/v1/nodes/"+request.Expected.Target.Hostname, purpose)
				if err == nil {
					_, parseErr := clusterbootstrap.ParsePreparedAdmissionNode(raw, request)
					clear(raw)
					if parseErr != nil {
						return reject("node_identity_or_state")
					}
					if purpose == sourceHTTPAdmissionHealth && !preparedAdmissionStartValid(time.Now(), request) {
						return reject("node_read_window_closed")
					}
					if refresh(current) != nil {
						return reject("native_custody_after_node")
					}
					return nil
				}
				clear(raw)
				check := "node_api_unavailable"
				if err == errBootstrapStartupReadTimeout {
					check = "node_authenticated_timeout"
				} else if err != errBootstrapStartupAPIUnavailable {
					return reject("node_read_rejected")
				}
				if purpose != sourceHTTPAdmissionHealth || retries >= 4 {
					return reject(check)
				}
				delay := (time.Second / 2) << retries
				if !time.Now().Add(delay).Before(time.Unix(request.StartBefore, 0)) {
					return reject("node_read_window_closed")
				}
				retries++
				report(check, "reobserving")
				select {
				case <-current.Done():
					return reject("context_closed")
				case <-ctx.Done():
					return reject("context_closed")
				case <-time.After(delay):
				}
			}
		}
		if prove(ctx) != nil {
			return errPreparedAdmission
		}
		guarded := context.WithValue(ctx, preparedAdmissionCheckKey{}, (func(context.Context) error)(prove))
		err = action(guarded)
		// A real probe failure must not become retryable just because the
		// window also elapsed during the final check.
		mu.Lock()
		actionFailed = err != nil && !windowExpired
		mu.Unlock()
		if final := prove(ctx); final != nil {
			return errors.Join(err, final)
		}
		return err
	})
	if expired && err != nil && ctx.Err() == nil {
		return errPreparedHealthWindow
	}
	return err
}

func readPreparedAdmissionAcknowledgement(ctx context.Context, client *http.Client, token, payload string) (raw []byte, resultErr error) {
	request, err := clusterbootstrap.DecodePreparedAdmissionRequest(payload)
	if err != nil || client == nil || ctx.Err() != nil || len(token) < 32 || len(token) > 4096 {
		return nil, errPreparedAdmission
	}
	body, err := json.Marshal(actionRequest{Verb: clusterbootstrap.PreparedAdmissionVerb, Params: map[string]any{"payload": payload}})
	if err != nil {
		return nil, errPreparedAdmission
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://node-manager/v1/action", bytes.NewReader(body))
	if err != nil {
		return nil, errPreparedAdmission
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(managerTokenHeader, token)
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	copyClient.Transport = sourceNetworkResponseTransport{transport}
	response, err := copyClient.Do(req)
	if err != nil {
		return nil, errPreparedAdmission
	}
	defer func() {
		if response.Body.Close() != nil || ctx.Err() != nil {
			clear(raw)
			raw, resultErr = nil, errPreparedAdmission
		}
	}()
	if response.StatusCode == http.StatusUnprocessableEntity && request.Action == "InspectHealth" {
		// Match the complete canonical writeJSON envelope including its
		// terminator. Never treat a status code alone as proof of expiry.
		want, _ := json.Marshal(map[string]string{"error": "node_action_failed", "message": preparedHealthWindowMessage(request), "verb": clusterbootstrap.PreparedAdmissionVerb})
		got, readErr := io.ReadAll(io.LimitReader(response.Body, int64(len(want)+2)))
		if readErr == nil && bytes.Equal(got, append(want, '\n')) {
			return nil, errPreparedHealthWindow
		}
	}
	if response.StatusCode != http.StatusOK {
		return nil, errPreparedAdmission
	}
	raw, err = io.ReadAll(io.LimitReader(response.Body, 4097))
	if err != nil || ctx.Err() != nil || clusterbootstrap.ValidatePreparedAdmissionAcknowledgement(raw, request) != nil {
		return nil, errPreparedAdmission
	}
	return raw, nil
}

// Only the guarded, journal-bound prepared request can select the fixed
// private recipes. No secret, request body or caller-supplied path crosses
// into the renderer. The original controller retains execution authority.
func (m *manager) preparedSelector(ctx context.Context, q clusterbootstrap.PreparedAdmissionRequest) (string, error) {
	e, t := q.Expected, q.Expected.Target
	guard, _ := ctx.Value(preparedAdmissionCheckKey{}).(func(context.Context) error)
	if !clusterbootstrap.PrivateInitialization || m.joined == nil || m.installed != nil || m.repoRoot != defaultRepoRoot ||
		guard == nil || guard(ctx) != nil || q.Validate() != nil || !q.RequireMemberBoot || !preparedAdmissionStartValid(time.Now(), q) ||
		e.Source.Development == "" || t.Hostname != m.nodeName || e.EdgeVIP != e.ControlPlaneVIP || q.Action != "RedeployRevision" {
		return "", errPreparedAdmission
	}
	c, _, err := clusterbootstrap.ReadDevelopmentCatalog(voterCatalogPath, e.Source.Release, e.Source.SourceSHA, e.Source.Repository)
	if err != nil || c.Expected() != e.Source {
		return "", errPreparedAdmission
	}
	manifest, err := readBootstrapManifest(voterCatalogPath, c)
	if err != nil || verifyServingDevelopmentHelper("/proc/self/exe", preparedManagerBinary, defaultRevisionPath, manifest.ManagerSHA256(), e.Source.SourceSHA) != nil ||
		!preparedRecipesMatch(ctx, m.repoRoot, c.SourceTree()) {
		return "", errPreparedAdmission
	}
	root, err := os.OpenRoot("/")
	if err != nil {
		return "", errPreparedAdmission
	}
	defer root.Close()
	if q.VerifyPreparedEnvironment(ctx, root, manifest.BundleSHA256()) != nil || guard(ctx) != nil {
		return "", errPreparedAdmission
	}
	return "BOREALIS_C2_PREPARED_MEMBER=" + strings.Join([]string{t.ClusterID, t.OperationID, strconv.FormatInt(t.OperationAttempt, 10), t.Hostname, q.Receipt.Node.NodeUID,
		e.EdgeVIP, e.K3sVersion, e.Source.Release, q.Receipt.RuntimeManifestSHA256, q.Receipt.ExpectedSHA256}, ","), nil
}

// Joining hosts retain an authenticated source tree identity.
// Compare the on-disk recipes to that exact tree. Ignore the index, attributes,
// replacement refs and any assumption that a clean HEAD proves file content.
func preparedRecipesMatch(ctx context.Context, root, tree string) bool {
	if !shaPattern.MatchString(tree) {
		return false
	}
	const d = "Data/Engine/K3s/cluster/"
	files := []string{"Engine.sh", d + "cluster-node-workflow.sh", d + "render-first-host.py", d + "reconcile-node-workloads.py", d + "controller.yaml", d + "conversion_writers.py", d + "public-edge-tls.py"}
	refs := []string{"--no-replace-objects", "rev-parse", "HEAD^{tree}"}
	for _, path := range files {
		f, err := openBootstrapPublicFile(filepath.Join(root, path), 2<<20)
		if err != nil || f.Close() != nil {
			return false
		}
		refs = append(refs, tree+":"+path)
	}
	out, err := runGit(ctx, root, refs...)
	if err != nil {
		return false
	}
	pins := strings.Fields(out)
	if len(pins) != len(files)+1 || pins[0] != tree {
		return false
	}
	digests, err := runGit(ctx, root, append([]string{"--no-replace-objects", "hash-object", "--no-filters", "--"}, files...)...)
	return err == nil && strings.Join(pins[1:], "\n")+"\n" == digests
}
