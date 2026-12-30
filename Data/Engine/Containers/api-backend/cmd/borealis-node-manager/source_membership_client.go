package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"
)

// Fixed read-only client. Socket/token/output paths remain existing local contract.
func sourceMembershipClient(args []string) error {
	jobUID, podUID := os.Getenv("BOREALIS_SOURCE_JOB_UID"), os.Getenv("BOREALIS_SOURCE_POD_UID")
	if len(args) != 2 || !clusterbootstrap.ValidSourceReceiptIdentity(args[0], jobUID, podUID) {
		return clusterbootstrap.MembershipFailure("membership_request")
	}
	if _, err := clusterbootstrap.DecodeMembershipObservationRequest(args[1]); err != nil {
		return clusterbootstrap.MembershipFailure("membership_request")
	}
	return nativeReceiptClient(func(ctx context.Context, c *http.Client, token string) ([]byte, error) {
		return readSourceMembershipReceipt(ctx, c, token, args[0], jobUID, podUID, args[1])
	})
}

// Fixed socket, credential and termination-log target. The client selects
// exactly one typed RPC, never a caller-supplied path or command.
func nativeReceiptClient(send func(context.Context, *http.Client, string) ([]byte, error)) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	file, err := os.OpenFile(defaultSecretPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return clusterbootstrap.MembershipFailure("membership_manager_credentials")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return clusterbootstrap.MembershipFailure("membership_manager_credentials")
	}
	raw, err := io.ReadAll(io.LimitReader(file, 4097))
	_ = file.Close()
	if err != nil || len(raw) > 4096 {
		return clusterbootstrap.MembershipFailure("membership_manager_credentials")
	}
	defer clear(raw)
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", defaultSocketPath)
	}, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	receipt, err := send(ctx, &http.Client{Transport: transport}, strings.TrimSpace(string(raw)))
	if err != nil {
		return err
	}
	// Kubelet provides this writable file even with a read-only container root.
	// Never create a replacement or follow a symlink supplied by another path.
	output, err := os.OpenFile("/dev/termination-log", os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return clusterbootstrap.MembershipFailure("membership_receipt_write")
	}
	defer output.Close()
	info, err = output.Stat()
	if err != nil || !info.Mode().IsRegular() || output.Truncate(0) != nil {
		return clusterbootstrap.MembershipFailure("membership_receipt_write")
	}
	if n, err := output.Write(receipt); err != nil || n != len(receipt) || output.Sync() != nil {
		return clusterbootstrap.MembershipFailure("membership_receipt_write")
	}
	return nil
}

func readSourceMembershipReceipt(ctx context.Context, client *http.Client, token, nonce, jobUID, podUID, payload string) (receipt []byte, receiptErr error) {
	request, err := clusterbootstrap.DecodeMembershipObservationRequest(payload)
	if client == nil || ctx.Err() != nil || len(token) < 32 || len(token) > 4096 || err != nil || !clusterbootstrap.ValidSourceReceiptIdentity(nonce, jobUID, podUID) {
		return nil, clusterbootstrap.MembershipFailure("membership_request")
	}
	raw, err := json.Marshal(actionRequest{Verb: "InspectSourceMembership", Params: map[string]any{"payload": payload}})
	if err != nil || len(raw) > maxRequestBytes {
		return nil, clusterbootstrap.MembershipFailure("membership_request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://node-manager/v1/action", strings.NewReader(string(raw)))
	if err != nil {
		return nil, clusterbootstrap.MembershipFailure("membership_request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(managerTokenHeader, token)
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := copyClient.Do(req)
	if err != nil {
		return nil, clusterbootstrap.MembershipFailure("membership_manager_transport")
	}
	defer func() {
		closeErr := response.Body.Close()
		// The capability contract joins its owned response body before exposing
		// proof. Never close the caller's shared client/transport or reuse proof
		// after late cancellation. Legacy membership-only behavior is unchanged.
		if request.RequireListenerProof && (closeErr != nil || ctx.Err() != nil) {
			clear(receipt)
			receipt = nil
			switch ctx.Err() {
			case context.Canceled:
				receiptErr = clusterbootstrap.MembershipFailure("membership_canceled")
			case context.DeadlineExceeded:
				receiptErr = clusterbootstrap.MembershipFailure("membership_deadline")
			default:
				receiptErr = clusterbootstrap.MembershipFailure("membership_cleanup")
			}
		}
	}()
	if response.StatusCode != http.StatusOK {
		if response.StatusCode == http.StatusUnprocessableEntity {
			// Forward only a known native predicate. The private HTTP body is never logged.
			var failure struct{ Error, Verb, Message string }
			data, readErr := io.ReadAll(io.LimitReader(response.Body, 513))
			if readErr == nil && len(data) <= 512 && json.Unmarshal(data, &failure) == nil &&
				failure.Verb == "InspectSourceMembership" && failure.Error == "node_action_failed" {
				check := clusterbootstrap.MembershipFailure(failure.Message)
				if check.ExitCode() != 1 {
					return nil, check
				}
			}
		}
		return nil, clusterbootstrap.MembershipFailure("membership_manager_response")
	}
	raw, err = io.ReadAll(io.LimitReader(response.Body, clusterbootstrap.MembershipObservationResponseLimit+1))
	if err != nil || ctx.Err() != nil {
		return nil, clusterbootstrap.MembershipFailure("membership_manager_response")
	}
	receipt, err = clusterbootstrap.NewMembershipObservationReceipt(raw, request, nonce, jobUID, podUID)
	if err != nil {
		return nil, clusterbootstrap.MembershipFailure("membership_receipt")
	}
	return receipt, nil
}

func (m *manager) inspectSourceMembership(ctx context.Context, params map[string]any) (map[string]any, error) {
	payload, ok := params["payload"].(string)
	if !ok || len(params) != 1 {
		return nil, clusterbootstrap.MembershipFailure("membership_request")
	}
	request, err := clusterbootstrap.DecodeMembershipObservationRequest(payload)
	if err != nil {
		return nil, clusterbootstrap.MembershipFailure("membership_request")
	}
	result, err := m.observeBootstrapMembership(ctx, bootstrapMembershipObservationRequest(request), func(ctx context.Context) error { return ctx.Err() })
	if err != nil {
		return nil, err
	}
	encoded, err := clusterbootstrap.EncodeMembershipObservationResult(result, request)
	if err != nil {
		return nil, clusterbootstrap.MembershipFailure("membership_receipt")
	}
	return map[string]any{"membership_observation": encoded}, nil
}
