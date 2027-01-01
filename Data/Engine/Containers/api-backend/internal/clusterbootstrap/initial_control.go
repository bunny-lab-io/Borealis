package clusterbootstrap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const InitialControlVerb = "InitialController"
const (
	ObserveInitial    = "observe"
	ClaimInitial      = "claim"
	CompleteInitial   = "complete"
	BoundInitial      = "bound"
	SealedInitial     = "sealed"
	ClaimedInitial    = "claimed"
	FinalizingInitial = "finalizing"
	ReadyInitial      = "ready"
)

// The binding commits the entire immutable native plan and journal identity.
// No paths, arbitrary actions, leases or credentials are accepted on the wire.
type InitialRequest struct {
	// Current broker observation, corroborated independently at the host.
	// It can only veto privileged creation. No key or grant travels here.
	APIWitness                                                                 string `json:",omitempty"`
	Revision                                                                   string `json:",omitempty"`
	Action, Nonce, Binding, Node, Deployment, Holder, ControllerPod, Container string
	Expires                                                                    int64
}
type InitialCaller struct{ Job, Pod string }
type InitialAnswer struct {
	Caller                    InitialCaller
	Challenge, Stage, Receipt string
	// Current placement observed under the host lock during restricted setup.
	// This is a veto only. Readers still check current SQL authority and Pod.
	Setup map[string]string
	// True only after native reconciliation confirmed healthy restricted setup.
	// This can suppress redundant requests. It never authorizes an action.
	AwaitingUnlock bool `json:",omitempty"`
}

func (r InitialRequest) Challenge() string {
	raw, _ := json.Marshal(r)
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
}
func (r InitialRequest) Valid(now time.Time) bool {
	return (r.APIWitness == "" || r.Action == CompleteInitial && strings.HasPrefix(r.APIWitness, "sha256:") && digestPattern.MatchString(r.APIWitness[7:])) &&
		r.Revision == "" && (r.Action == ObserveInitial || r.Action == ClaimInitial || r.Action == CompleteInitial) &&
		digestPattern.MatchString(r.Container) && nonzeroPreparationUUID(r.Nonce) && nonzeroPreparationUUID(r.ControllerPod) && nonzeroPreparationUUID(r.Deployment) &&
		r.Deployment != r.ControllerPod && r.Nonce != r.ControllerPod && r.Nonce != r.Deployment &&
		sessionHostname.MatchString(r.Node) && len(r.Holder) <= 253 && strings.HasPrefix(r.Holder, "borealis-cluster-controller-") &&
		!strings.ContainsAny(r.Holder, "/\n\r \t") &&
		strings.HasPrefix(r.Binding, "sha256:") && digestPattern.MatchString(r.Binding[7:]) &&
		now.Before(time.UnixMilli(r.Expires)) && !time.UnixMilli(r.Expires).After(now.Add(25*time.Second))
}
func DecodeInitialRequest(raw string, now time.Time) (InitialRequest, error) {
	var q InitialRequest
	if len(raw) > 1024 || json.Unmarshal([]byte(raw), &q) != nil || !q.Valid(now) {
		return InitialRequest{}, ErrSessionAuthority
	}
	canonical, _ := json.Marshal(q)
	if raw != string(canonical) {
		return InitialRequest{}, ErrSessionAuthority
	}
	return q, nil
}

type initialAction struct {
	Verb   string `json:"verb"`
	Params struct {
		Caller  InitialCaller
		Request InitialRequest
	} `json:"params"`
}

func initialWireRequest(q InitialRequest, who InitialCaller) []byte {
	a := initialAction{Verb: InitialControlVerb}
	a.Params.Caller, a.Params.Request = who, q
	raw, _ := json.Marshal(a)
	return raw
}
func (q InitialRequest) caller(w InitialCaller) bool {
	return ValidSourceReceiptIdentity(q.Nonce, w.Job, w.Pod) && w.Job != w.Pod && w.Job != q.ControllerPod && w.Pod != q.ControllerPod && w.Pod != q.Deployment && w.Job != q.Deployment && q.Nonce != w.Job && q.Nonce != w.Pod
}
func (a InitialAnswer) valid(q InitialRequest, who InitialCaller) bool {
	if a.Caller != who || a.Challenge != q.Challenge() || !q.caller(who) || !strings.HasPrefix(a.Receipt, "sha256:") ||
		!digestPattern.MatchString(a.Receipt[7:]) {
		return false
	}
	if a.AwaitingUnlock && (q.Action != CompleteInitial || (a.Stage != ClaimedInitial && a.Stage != FinalizingInitial) || len(a.Setup) != 1 || !nonzeroPreparationUUID(a.Setup["api-backend"])) {
		return false
	}
	switch a.Stage {
	case BoundInitial, SealedInitial:
		return q.Action == ObserveInitial && len(a.Setup) == 0
	case ClaimedInitial, FinalizingInitial, ReadyInitial:
		// A final native receipt alone is not evidence of SQL completion.
		if a.Stage == ReadyInitial && (q.Action != CompleteInitial || len(a.Setup) != 0) {
			return false
		}
		if q.Action != CompleteInitial && len(a.Setup) != 0 || q.Action == ClaimInitial && a.Stage != ClaimedInitial {
			return false
		}
		seen := map[string]bool{who.Job: true, who.Pod: true, q.ControllerPod: true, q.Deployment: true}
		for role, uid := range a.Setup {
			if (role != "api-backend" && role != "job-scheduler" && role != "borealis-operator") || !nonzeroPreparationUUID(uid) || uid == q.Deployment || seen[uid] {
				return false
			}
			seen[uid] = true
		}
		return true
	}
	return false
}
func ParseInitialAnswer(raw []byte, q InitialRequest, who InitialCaller) (InitialAnswer, error) {
	var a InitialAnswer
	if !q.Valid(time.Now()) || len(raw) > SourceNetworkReceiptLimit || json.Unmarshal(raw, &a) != nil || !a.valid(q, who) {
		return InitialAnswer{}, ErrSessionAuthority
	}
	canonical, _ := json.Marshal(a)
	if !bytes.Equal(canonical, raw) {
		return InitialAnswer{}, ErrSessionAuthority
	}
	return a, nil
}

// The listener supplies current kernel peer identity from the existing Unix
// connection, never the payload. The native authority also verifies the exact
// owning Job, image, controller Pod, journal, operation and database.
type InitialManager struct {
	Node    string
	Peer    func(context.Context, InitialCaller) (container string, recheck func(context.Context) error, close func(), err error)
	Control func(context.Context, InitialRequest, InitialCaller, string, func(context.Context) error) (InitialAnswer, error)
}

func (m *InitialManager) Accept(ctx context.Context, raw []byte) (InitialAnswer, error) {
	var action initialAction
	if !PrivateInitialization || IsPairExecutor() || m == nil || m.Peer == nil || m.Control == nil || len(raw) > 2048 || json.Unmarshal(raw, &action) != nil {
		return InitialAnswer{}, ErrSessionAuthority
	}
	q, who := action.Params.Request, action.Params.Caller
	if q.Node != m.Node || !q.Valid(time.Now()) || !q.caller(who) || !bytes.Equal(raw, initialWireRequest(q, who)) {
		return InitialAnswer{}, ErrSessionAuthority
	}
	ctx, done := context.WithDeadline(ctx, time.UnixMilli(q.Expires))
	defer done()
	id, check, close, err := m.Peer(ctx, who)
	if close == nil {
		return InitialAnswer{}, ErrSessionAuthority
	}
	defer close()
	if err != nil || check == nil || !digestPattern.MatchString(id) || check(ctx) != nil {
		return InitialAnswer{}, ErrSessionAuthority
	}
	a, err := m.Control(ctx, q, who, id, check)
	if err != nil || ctx.Err() != nil || check(ctx) != nil || !a.valid(q, who) {
		return InitialAnswer{}, ErrSessionAuthority
	}
	return a, nil
}

func RequestInitial(ctx context.Context, client *http.Client, token string, q InitialRequest, who InitialCaller) ([]byte, error) {
	if !PrivateInitialization || IsPairExecutor() || client == nil || len(token) < 32 || len(token) > 4096 || !q.Valid(time.Now()) ||
		!q.caller(who) {
		return nil, ErrSessionAuthority
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://node-manager/v1/action", bytes.NewReader(initialWireRequest(q, who)))
	if err != nil {
		return nil, ErrSessionAuthority
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Borealis-Node-Manager-Token", token)
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return nil, ErrMutationUnknown
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4097))
	closeErr := resp.Body.Close()
	var reply struct {
		OK     bool            `json:"ok"`
		Verb   string          `json:"verb"`
		Result json.RawMessage `json:"result"`
	}
	if readErr != nil || closeErr != nil || len(raw) > 4096 || resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &reply) != nil ||
		!reply.OK || reply.Verb != InitialControlVerb || !q.Valid(time.Now()) || ctx.Err() != nil {
		return nil, ErrMutationUnknown
	}
	if _, err := ParseInitialAnswer(reply.Result, q, who); err != nil {
		return nil, err
	}
	return reply.Result, nil
}
