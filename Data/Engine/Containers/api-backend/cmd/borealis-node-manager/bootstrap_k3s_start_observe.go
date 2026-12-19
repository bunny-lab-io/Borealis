package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"borealis/api-backend/internal/engineidentity"
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"os"
	"time"
)

func observeBootstrapK3sStartup(ctx context.Context, expected clusterbootstrap.PreparationExpected, source engineidentity.Binding, join *clusterbootstrap.K3sJoinMaterial, check func(context.Context) error) (clusterbootstrap.K3sStartedObservation, error) {
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		return clusterbootstrap.K3sStartedObservation{}, errBootstrapSource
	}
	root, err := os.OpenRoot("/")
	if err != nil {
		return clusterbootstrap.K3sStartedObservation{}, errBootstrapSource
	}
	defer root.Close()
	return observeBootstrapK3sStartupAt(ctx, root, expected, source, join, bootstrapJoinedHostCheck(expected, check), newBootstrapJoinedNodeClient)
}

func observeBootstrapK3sStartupAt(ctx context.Context, root *os.Root, expected clusterbootstrap.PreparationExpected, source engineidentity.Binding, join *clusterbootstrap.K3sJoinMaterial,
	check func(context.Context) error, clientFor func(*tls.Config) *http.Client) (clusterbootstrap.K3sStartedObservation, error) {
	// Preserve the original member and Node identities across registration rounds.
	window, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	var prior clusterbootstrap.K3sMembership
	var registration bootstrapRegisteringNode
	var lastWaiting bootstrapSourceStage
	for {
		var result clusterbootstrap.K3sStartedObservation
		pending := false
		stage := bootstrapSourceStage("startup.client_custody")
		started := time.Now()
		err := withBootstrapJoinedK3sClientAt(window, root, expected, source, join, check, clientFor, true, func(ctx context.Context, refresh func(context.Context) error, request func(context.Context, string) ([]byte, error), name string) error {
			// Only a verified transient response can yield this round. Returning nil
			// here still requires the existing post-consumer custody/authority checks.
			readFailure := func(err error) error {
				if err == errBootstrapStartupReadTimeout || err == errBootstrapStartupAPIUnavailable {
					pending = true
					return nil
				}
				return errBootstrapSource
			}
			get := func(ctx context.Context, path string) ([]byte, error) {
				raw, err := request(ctx, path)
				if err == nil || err == errBootstrapNodeNotRegistered {
					return raw, err
				}
				phase := bootstrapSourceStage("startup.node")
				switch path {
				case "/db/info":
					phase = "startup.membership"
				case "/version":
					phase = "startup.version"
				}
				switch err {
				case errBootstrapStartupReadTimeout:
					stage = phase + ".response_timeout"
				case errBootstrapStartupAPIUnavailable:
					stage = phase + ".http_unavailable"
				default:
					stage = phase + ".http_or_custody_rejected"
				}
				return raw, err
			}
			read := func() (clusterbootstrap.K3sMembership, error) {
				raw, err := get(ctx, "/db/info")
				defer clear(raw)
				if err != nil {
					return clusterbootstrap.K3sMembership{}, err
				}
				return clusterbootstrap.ParseK3sMembership(raw, expected, name)
			}
			stage = "startup.membership_before"
			before, err := read()
			if err != nil {
				return readFailure(err)
			}
			if prior.LocalID != 0 && !bootstrapStartupMembershipContinues(prior, before) {
				return errBootstrapSource
			}
			prior = before
			stage = "startup.node_identity"
			node, err := observeBootstrapJoinedNodeRegistration(ctx, expected, refresh, get, &registration)
			if err == errBootstrapNodeNotRegistered || err == errBootstrapNodeRegistering {
				pending = true
				return nil
			}
			if err != nil {
				return readFailure(err)
			}
			stage = "startup.membership_after"
			after, err := read()
			if err != nil {
				return readFailure(err)
			}
			if !bootstrapStartupMembershipContinues(before, after) {
				return errBootstrapSource
			}
			prior = after
			if !node.Ready {
				stage = "startup.node_readiness"
				pending = true
				return nil
			}
			result = clusterbootstrap.K3sStartedObservation{Node: node, Membership: after}
			return nil
		})
		if err != nil {
			startupObservationEvent(window, stage, "failed", started)
			return clusterbootstrap.K3sStartedObservation{}, errBootstrapSource
		}
		if !pending {
			return result, nil
		}
		if stage != lastWaiting {
			startupObservationEvent(window, stage, "waiting", started)
			lastWaiting = stage
		}
		select {
		case <-window.Done():
			startupObservationEvent(window, stage+".deadline_or_cancellation", "failed", started)
			return clusterbootstrap.K3sStartedObservation{}, errBootstrapSource
		case <-time.After(time.Second):
		}
	}
}

var errBootstrapStartupReadTimeout = errors.New("authenticated startup read timed out")
var errBootstrapStartupAPIUnavailable = errors.New("authenticated startup API temporarily unavailable")
var errBootstrapNodeRegistering = errors.New("verified Node identity awaiting kubelet status")

func startupObservationEvent(ctx context.Context, stage bootstrapSourceStage, status string, started time.Time) {
	if observe, ok := ctx.Value(bootstrapHostStepObserverKey{}).(bootstrapHostStepObserver); ok {
		observe(stage, status, time.Since(started))
	}
}

var errBootstrapNodeNotRegistered = errors.New("expected Kubernetes Node has not registered")

func bootstrapStartupMembershipContinues(before, after clusterbootstrap.K3sMembership) bool {
	if before.LocalID != after.LocalID {
		return false
	}
	// Approved peers may register/promote while startup converges. Existing
	// member identity cannot disappear/change; a voter cannot become learner.
	for _, prior := range before.Members {
		found := false
		for _, current := range after.Members {
			if prior.ID != current.ID {
				continue
			}
			if prior.Address != current.Address || prior.Name != "" && prior.Name != current.Name || !prior.Learner && current.Learner {
				return false
			}
			found = true
		}
		if !found {
			return false
		}
	}
	return true
}
