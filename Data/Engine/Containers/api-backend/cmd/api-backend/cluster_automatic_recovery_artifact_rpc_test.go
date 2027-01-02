package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func recoveryArtifactFixture(t *testing.T) (string, clusterRecoveryArtifactRequest, *recoveryArtifactEndpoint) {
	t.Helper()
	secret := strings.Repeat("private-test-key", 3)
	q := clusterRecoveryArtifactRequest{
		Version: 1, ID: newClusterUUID(), AdmissionID: newClusterUUID(), OperationID: newClusterUUID(), Attempt: 1,
		Node: clusterAutomaticRecoveryNodeBinding{ClusterID: newClusterUUID(), KubeSystemUID: newClusterUUID(), NodeID: newClusterUUID(),
			NodeName: "engine-02", NodeUID: newClusterUUID(), Controller: "controller-original"},
		Pod: "api-backend-engine-02-abcd-1", PodUID: newClusterUUID(), ArtifactID: "engine-01234567890123456789", ExpiresAt: time.Now().Add(5 * time.Second).Unix(),
	}
	q.Step = "node:" + q.Node.NodeID + ":minimum_ready_soak"
	request, err := recoveryArtifactCipher(secret, "request")
	if err != nil {
		t.Fatal(err)
	}
	response, err := recoveryArtifactCipher(secret, "response")
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("c", 64)
	authority := clusterRecoveryArtifactAuthority{Node: q.Node, AdmissionID: q.AdmissionID, Step: q.Step}
	authority.ArtifactID, authority.ManifestSHA256 = q.ArtifactID, digest
	ep := &recoveryArtifactEndpoint{request: request, response: response, local: clusterExistingIdentitySourceProcess{q.Pod, q.PodUID, q.Node.NodeName},
		authority: func(context.Context, clusterRecoveryArtifactRequest) (clusterRecoveryArtifactAuthority, error) {
			return authority, nil
		},
		read: func() (string, error) { return digest, nil }, active: make(chan struct{}, 1), seen: make(map[string]int64),
	}
	return secret, q, ep
}

func recoveryArtifactCall(ctx context.Context, ep *recoveryArtifactEndpoint, path string, raw []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw)).WithContext(ctx)
	r.Header.Set("Content-Type", clusterSSHSourceBrokerMedia)
	w := httptest.NewRecorder()
	ep.ServeHTTP(w, r)
	return w
}

func TestRecoveryArtifactRPC(t *testing.T) {
	secret, q, ep := recoveryArtifactFixture(t)
	raw, err := encodeRecoveryArtifactRequest(secret, q, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	w := recoveryArtifactCall(context.Background(), ep, clusterRecoveryArtifactPath, raw)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != clusterSSHSourceBrokerMedia {
		t.Fatalf("read status %d", w.Code)
	}
	digest, err := decodeRecoveryArtifactResponse(secret, q, w.Body.Bytes(), time.Now())
	if err != nil || digest != strings.Repeat("c", 64) || strings.Contains(w.Body.String(), digest) {
		t.Fatal("authenticated digest missing or exposed")
	}
	if _, err := decodeRecoveryArtifactResponse(secret, q, raw, time.Now()); err == nil {
		t.Fatal("request accepted as reply")
	}
	for _, alter := range []func(*clusterRecoveryArtifactRequest){
		func(c *clusterRecoveryArtifactRequest) { c.ID = newClusterUUID() },
		func(c *clusterRecoveryArtifactRequest) { c.Attempt++ },
		func(c *clusterRecoveryArtifactRequest) { c.PodUID = newClusterUUID() },
		func(c *clusterRecoveryArtifactRequest) { c.Step = "node:" + c.Node.NodeID + ":minimum_role_soak" },
	} {
		other := q
		alter(&other)
		if _, err := decodeRecoveryArtifactResponse(secret, other, w.Body.Bytes(), time.Now()); err == nil {
			t.Fatal("reply accepted for another request")
		}
	}
	if _, err := decodeRecoveryArtifactResponse(secret, q, w.Body.Bytes(), time.Unix(q.ExpiresAt, 0)); err == nil {
		t.Fatal("expired reply accepted")
	}
	if w := recoveryArtifactCall(context.Background(), ep, clusterRecoveryArtifactPath, raw); w.Code == http.StatusOK {
		t.Fatal("replayed request accepted")
	}
}

func TestRecoveryArtifactRPCActivePodOnCandidateNamedNode(t *testing.T) {
	secret, q, ep := recoveryArtifactFixture(t)
	q.Node.NodeName = "engine-candidate-01-" + strings.Repeat("n", 36)
	base := maintenanceAPIDeploymentName(q.Node.NodeName) + "-7846db5576-"
	q.Pod = base[:58] + "r6h9v" // Kubernetes shortens the prefix before its five-byte suffix.
	ep.local.NodeName, ep.local.PodName = q.Node.NodeName, q.Pod
	check := ep.authority
	ep.authority = func(ctx context.Context, request clusterRecoveryArtifactRequest) (clusterRecoveryArtifactAuthority, error) {
		a, err := check(ctx, request)
		a.Node = q.Node
		return a, err
	}
	wire, err := encodeRecoveryArtifactRequest(secret, q, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	w := recoveryArtifactCall(context.Background(), ep, clusterRecoveryArtifactPath, wire)
	if w.Code != http.StatusOK {
		t.Fatalf("active Pod rejected: HTTP %d", w.Code)
	}
	q.Pod += "x"
	if _, err := encodeRecoveryArtifactRequest(secret, q, time.Now()); err == nil {
		t.Fatal("oversized generated Pod name accepted")
	}
}

func TestRecoveryArtifactRPCInterruptedRequestBody(t *testing.T) {
	for _, mode := range []string{"close failure", "cancellation during close"} {
		t.Run(mode, func(t *testing.T) {
			secret, q, ep := recoveryArtifactFixture(t)
			wire, err := encodeRecoveryArtifactRequest(secret, q, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := httptest.NewRequest(http.MethodPost, clusterRecoveryArtifactPath, nil).WithContext(ctx)
			r.Header.Set("Content-Type", clusterSSHSourceBrokerMedia)
			r.Body = recoveryApplicationCleanupBody{bytes.NewReader(wire), func() error {
				if mode == "close failure" {
					return errClusterUnavailable
				}
				cancel()
				return nil
			}}
			calls := 0
			ep.authority = func(context.Context, clusterRecoveryArtifactRequest) (clusterRecoveryArtifactAuthority, error) {
				calls++
				return clusterRecoveryArtifactAuthority{}, errClusterConflict
			}
			w := httptest.NewRecorder()
			ep.ServeHTTP(w, r)
			if w.Code != http.StatusServiceUnavailable || calls != 0 || w.Body.Len() != 0 {
				t.Fatal("incomplete request reached restore authority")
			}
		})
	}
}

func TestRecoveryArtifactRPCRejectsBeforeReading(t *testing.T) {
	for _, scenario := range []string{"wrong key", "tamper", "expired", "future", "query", "oversize", "pod", "pod uid", "node", "artifact path", "authority missing", "different admission", "different artifact", "wrong phase", "ineligible phase"} {
		t.Run(scenario, func(t *testing.T) {
			secret, q, ep := recoveryArtifactFixture(t)
			checks, reads := 0, 0
			check := ep.authority
			ep.authority = func(ctx context.Context, q clusterRecoveryArtifactRequest) (clusterRecoveryArtifactAuthority, error) {
				checks++
				a, err := check(ctx, q)
				if scenario == "authority missing" {
					return a, errClusterConflict
				}
				return a, err
			}
			ep.read = func() (string, error) { reads++; return "", errClusterConflict }
			path := clusterRecoveryArtifactPath
			switch scenario {
			case "wrong key":
				secret = strings.Repeat("other", 9)
			case "expired":
				q.ExpiresAt = time.Now().Unix()
			case "future":
				q.ExpiresAt += 15
			case "query":
				path += "?file=other"
			case "pod":
				q.Pod += "-other"
			case "pod uid":
				q.PodUID = newClusterUUID()
			case "node":
				q.Node.NodeName = "engine-03"
			case "artifact path":
				q.ArtifactID = "../config"
			case "different admission":
				q.AdmissionID = newClusterUUID()
			case "different artifact":
				q.ArtifactID = "engine-00000000000000000000"
			case "wrong phase":
				q.Step = "node:" + q.Node.NodeID + ":minimum_role_soak"
			case "ineligible phase":
				q.Step = "node:" + q.Node.NodeID + ":restore_roles"
			}
			c, _ := recoveryArtifactCipher(secret, "request")
			wire, err := sealClusterSSHVIP(c, clusterRecoveryArtifactPath, q, clusterRecoveryArtifactWireLimit)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "tamper" {
				wire[len(wire)-1] ^= 1
			}
			if scenario == "oversize" {
				wire = make([]byte, clusterRecoveryArtifactWireLimit+1)
			}
			w := recoveryArtifactCall(context.Background(), ep, path, wire)
			wantChecks := 0
			if scenario == "authority missing" || scenario == "different admission" || scenario == "different artifact" || scenario == "wrong phase" {
				wantChecks = 1
			}
			if w.Code == http.StatusOK || w.Body.Len() != 0 || reads != 0 || checks != wantChecks {
				t.Fatalf("code=%d body=%d reads=%d checks=%d", w.Code, w.Body.Len(), reads, checks)
			}
		})
	}
}

func TestRecoveryArtifactRPCRejectsDriftAndReadFailure(t *testing.T) {
	for _, scenario := range []string{"changed authority", "changed phase", "changed digest", "read error"} {
		t.Run(scenario, func(t *testing.T) {
			secret, q, ep := recoveryArtifactFixture(t)
			reads := 0
			ep.read = func() (string, error) {
				reads++
				if scenario == "read error" {
					return "", errClusterUnavailable
				}
				if scenario == "changed digest" {
					return strings.Repeat("a", 64), nil
				}
				return strings.Repeat("c", 64), nil
			}
			check := ep.authority
			ep.authority = func(ctx context.Context, q clusterRecoveryArtifactRequest) (clusterRecoveryArtifactAuthority, error) {
				a, err := check(ctx, q)
				if reads != 0 && scenario == "changed authority" {
					a.Node.Controller = "other-controller"
				}
				if reads != 0 && scenario == "changed phase" {
					a.Step = "node:" + q.Node.NodeID + ":minimum_role_soak"
				}
				return a, err
			}
			wire, err := encodeRecoveryArtifactRequest(secret, q, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			w := recoveryArtifactCall(context.Background(), ep, clusterRecoveryArtifactPath, wire)
			if scenario == "changed digest" {
				digest, err := decodeRecoveryArtifactResponse(secret, q, w.Body.Bytes(), time.Now())
				if w.Code != http.StatusOK || reads != 1 || err != nil || digest != strings.Repeat("a", 64) {
					t.Fatal("mismatched bytes did not return their measured digest")
				}
				return
			}
			if w.Code != http.StatusServiceUnavailable || reads != 1 || w.Body.Len() != 0 {
				t.Fatal("changed or unavailable read produced evidence")
			}
		})
	}
}

func TestRecoveryArtifactRPCStalledMount(t *testing.T) {
	secret, q, ep := recoveryArtifactFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	ep.read = func() (string, error) {
		close(entered)
		<-release
		return "", errClusterUnavailable
	}
	wire, err := encodeRecoveryArtifactRequest(secret, q, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- recoveryArtifactCall(ctx, ep, clusterRecoveryArtifactPath, wire).Code }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("read did not start")
	}
	cancel()
	select {
	case code := <-done:
		if code != http.StatusServiceUnavailable {
			t.Fatal("cancelled read produced evidence")
		}
	case <-time.After(time.Second):
		t.Fatal("caller stuck waiting for the mount")
	}
	q.ID = newClusterUUID()
	wire, _ = encodeRecoveryArtifactRequest(secret, q, time.Now())
	if w := recoveryArtifactCall(context.Background(), ep, clusterRecoveryArtifactPath, wire); w.Code != http.StatusServiceUnavailable {
		t.Fatal("started a second read while mount was stalled")
	}
}

func TestRecoveryArtifactManifestFile(t *testing.T) {
	for _, scenario := range []string{"regular", "missing", "directory", "empty", "oversize", "symbolic link", "fifo", "wrong mount"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, recoveryManifestName)
			content := []byte("{\"artifact_id\":\"engine-01234567890123456789\"}\n")
			var err error
			switch scenario {
			case "regular", "wrong mount":
				err = os.WriteFile(path, content, 0600)
			case "directory":
				err = os.Mkdir(path, 0700)
			case "empty":
				err = os.WriteFile(path, nil, 0600)
			case "oversize":
				err = os.WriteFile(path, make([]byte, recoveryManifestLimit+1), 0600)
			case "symbolic link":
				if err = os.WriteFile(filepath.Join(root, "other"), content, 0600); err == nil {
					err = os.Symlink("other", path)
				}
			case "fifo":
				err = unix.Mkfifo(path, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			d, err := os.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			stat, err := recoveryArtifactStat(int(d.Fd()), "", unix.AT_EMPTY_PATH)
			if err != nil {
				t.Fatal(err)
			}
			mount := stat.Mnt_id
			if scenario == "wrong mount" {
				mount++
			}
			digest, err := readRecoveryManifestAt(int(d.Fd()), mount)
			if scenario == "regular" {
				if err != nil || digest != fmt.Sprintf("%x", sha256.Sum256(content)) {
					t.Fatal("wrong manifest digest")
				}
			} else if err == nil || digest != "" {
				t.Fatal("unexpected file qualified")
			}
		})
	}
}

func TestRecoveryArtifactManifestFileReplacement(t *testing.T) {
	root := t.TempDir()
	dir, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	path := filepath.Join(root, recoveryManifestName)
	for _, name := range []string{path, path + ".replacement"} {
		if err := os.WriteFile(name, []byte("same content"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	before, err := recoveryArtifactStat(int(dir.Fd()), recoveryManifestName, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".replacement", path); err != nil {
		t.Fatal(err)
	}
	if revalidateRecoveryManifest(int(dir.Fd()), before) == nil {
		t.Fatal("replacement inode accepted")
	}
}
