package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Only Kubernetes is replaced. Exercise the real named read, admission,
// creation, observation and canonical wire code, including response loss.
type initialSQLFacility struct {
	t                          *testing.T
	objects                    map[string]map[string]any
	req                        initialSQLRequest
	job, pod                   map[string]any
	service, endpoint, primary map[string]any
	dry, writes, observations  int
	admitted                   []byte
	fault                      string
	execute                    func(string) []byte
}

func testSQLLauncher(t *testing.T, q initialSQLRequest) (initialSQLLauncher, *initialSQLFacility) {
	f := &initialSQLFacility{t: t, req: q, objects: map[string]map[string]any{}}
	k := &kubernetesAPIClient{baseURL: "https://kube.invalid", httpClient: &http.Client{Transport: bootstrapRoundTripper(f.transport)}}
	l := initialSQLLauncher{kube: k, image: "borealis-engine/site-worker@sha256:" + strings.Repeat("c", 64)}
	cluster := sshStorageObject("postgresql.cnpg.io/v1", "Cluster", "borealis", "borealis-postgres")
	clusterSSHStorageMap(cluster, "metadata")["uid"] = q.Storage.ClusterUID
	const podName = "borealis-postgres-1"
	cluster["spec"] = map[string]any{"instances": 1, "bootstrap": map[string]any{"initdb": map[string]any{"database": "borealis", "owner": "borealis"}}}
	cluster["status"] = map[string]any{"instances": 1, "systemID": strconv.FormatUint(q.Storage.SystemID, 10), "currentPrimary": podName, "targetPrimary": podName, "readyInstances": 1}
	f.objects[clusterSSHStoragePostgresPath] = cluster
	labels := map[string]any{"cnpg.io/cluster": "borealis-postgres", "cnpg.io/instanceRole": "primary"}
	owner := func(obj map[string]any) []any {
		meta := clusterSSHStorageMap(obj, "metadata")
		return []any{map[string]any{"apiVersion": obj["apiVersion"], "kind": obj["kind"], "uid": meta["uid"], "name": meta["name"], "controller": true}}
	}
	secret := sshStorageObject("meta.k8s.io/v1", "PartialObjectMetadata", "borealis", initialAppSecret)
	sm := clusterSSHStorageMap(secret, "metadata")
	sm["ownerReferences"] = owner(cluster)
	sm["labels"] = map[string]any{"cnpg.io/cluster": "borealis-postgres", "cnpg.io/userType": "app", "cnpg.io/reload": "true", "app.kubernetes.io/managed-by": "cloudnative-pg"}
	sm["resourceVersion"] = "12"
	clusterSSHStorageMap(cluster, "status")["secretsResourceVersion"] = map[string]any{"applicationSecretVersion": "12"}
	f.objects[initialAppPath] = secret
	f.service = sshStorageObject("v1", "Service", "borealis", initialRWService)
	clusterSSHStorageMap(f.service, "metadata")["ownerReferences"] = owner(cluster)
	f.service["spec"] = map[string]any{"selector": labels, "type": "ClusterIP", "clusterIP": "10.43.1.7", "ports": []any{
		map[string]any{"name": "postgres", "port": 5432, "targetPort": 5432, "protocol": "TCP"},
	}}
	f.objects[initialRWServicePath] = f.service
	f.primary = sshStorageObject("v1", "Pod", "borealis", podName)
	clusterSSHStorageMap(f.primary, "metadata")["ownerReferences"] = owner(cluster)
	clusterSSHStorageMap(f.primary, "metadata")["labels"] = labels
	f.primary["spec"] = map[string]any{"nodeName": q.Member.Name}
	f.primary["status"] = map[string]any{"phase": "Running", "podIP": q.Primary, "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
	f.objects["/api/v1/namespaces/borealis/pods/"+podName] = f.primary
	slice := sshStorageObject("discovery.k8s.io/v1", "EndpointSlice", "borealis", initialRWService+"-abc23")
	clusterSSHStorageMap(slice, "metadata")["ownerReferences"] = owner(f.service)
	clusterSSHStorageMap(slice, "metadata")["labels"] = map[string]any{"kubernetes.io/service-name": initialRWService}
	slice["addressType"] = "IPv4"
	slice["ports"] = []any{map[string]any{"name": "postgres", "port": 5432, "protocol": "TCP"}}
	f.endpoint = map[string]any{"nodeName": q.Member.Name, "addresses": []string{q.Primary},
		"conditions": map[string]any{"ready": true, "serving": true, "terminating": false},
		"targetRef":  map[string]any{"kind": "Pod", "namespace": "borealis", "name": podName, "uid": clusterSSHStorageMap(f.primary, "metadata")["uid"]}}
	slice["endpoints"] = []any{f.endpoint}
	f.objects[initialRWSlicePath] = map[string]any{"apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSliceList", "metadata": map[string]any{}, "items": []any{slice}}
	return l, f
}

func (f *initialSQLFacility) transport(r *http.Request) (*http.Response, error) {
	path := r.URL.RequestURI()
	reply := func(code int, obj any) (*http.Response, error) {
		b, err := json.Marshal(obj)
		return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(b))}, err
	}
	if r.Method == http.MethodPost && r.URL.Path == initialJobPath {
		defer r.Body.Close()
		b, err := io.ReadAll(r.Body)
		var job map[string]any
		if err != nil || json.Unmarshal(b, &job) != nil || r.URL.Query().Get("fieldValidation") != "Strict" {
			f.t.Fatal("malformed initializer submission")
		}
		meta := clusterSSHStorageMap(job, "metadata")
		meta["uid"], meta["resourceVersion"] = newClusterUUID(), "4"
		template := clusterSSHStorageMap(clusterSSHStorageMap(job, "spec"), "template")
		spec := clusterSSHStorageMap(template, "spec")
		c := anySlice(spec["containers"])[0].(map[string]any)
		if r.URL.Query().Get("dryRun") == "All" {
			f.dry++
			f.admitted = b
			switch f.fault {
			case "credential changed before send":
				clusterSSHStorageMap(f.objects[initialAppPath], "metadata")["uid"] = newClusterUUID()
			case "denied":
				return reply(403, "sensitive admission text")
			case "job app":
				delete(clusterSSHStorageMap(meta, "labels"), "app.kubernetes.io/name")
			case "template app":
				clusterSSHStorageMap(clusterSSHStorageMap(template, "metadata"), "labels")["app.kubernetes.io/name"] = "foreign"
			case "job selector":
				clusterSSHStorageMap(meta, "labels")["borealis.io/initial-read-only"] = "true"
			case "template selector":
				clusterSSHStorageMap(clusterSSHStorageMap(template, "metadata"), "labels")["borealis.io/initial-read-only"] = "true"
			case "admission expansion":
				c["envFrom"] = []any{map[string]any{"secretRef": map[string]string{"name": "extra"}}}
			case "mount":
				spec["volumes"] = []any{map[string]string{"name": "host"}}
			case "sidecar":
				spec["initContainers"] = []any{c}
			case "interpolation":
				c["args"] = []string{"$(BOREALIS_DATABASE_URL)"}
			case "token":
				spec["automountServiceAccountToken"] = true
			case "wrong key":
				secret := clusterSSHStorageMap(clusterSSHStorageMap(anySlice(c["env"])[0].(map[string]any), "valueFrom"), "secretKeyRef")
				secret["key"] = "POSTGRES_PASSWORD"
			}
			return reply(201, job)
		}
		f.writes++
		if f.writes != 1 || !bytes.Equal(b, f.admitted) || path != initialJobPath+"?fieldValidation=Strict" {
			f.t.Fatal("duplicate or unreviewed submission")
		}
		if f.fault == "absent after send" {
			return nil, io.ErrUnexpectedEOF
		}
		f.job = job
		f.pod = sshStorageObject("v1", "Pod", "borealis", meta["name"].(string)+"-abc23")
		// The Job controller preserves template labels and adds its own.
		podLabels := copyMap(clusterSSHStorageMap(clusterSSHStorageMap(template, "metadata"), "labels"))
		podLabels["batch.kubernetes.io/controller-uid"], podLabels["batch.kubernetes.io/job-name"] = meta["uid"], meta["name"]
		clusterSSHStorageMap(f.pod, "metadata")["labels"] = podLabels
		clusterSSHStorageMap(f.pod, "metadata")["ownerReferences"] = []any{map[string]any{"apiVersion": "batch/v1", "kind": "Job", "name": meta["name"], "controller": true, "uid": meta["uid"]}}
		f.pod["spec"] = spec
		arg := anySlice(c["args"])[0].(string)
		wire, err := base64.RawURLEncoding.DecodeString(arg)
		expected, _ := json.Marshal(f.req)
		refs := anySlice(c["env"])
		if err != nil || !bytes.Equal(wire, expected) || !sourceJSONEqual(c["command"], []string{"/usr/local/bin/borealis-initial-db"}) ||
			len(anySlice(c["args"])) != 1 || len(refs) != 1 || c["envFrom"] != nil || c["volumeMounts"] != nil ||
			spec["automountServiceAccountToken"] != false || spec["serviceAccountName"] != "default" || spec["volumes"] != nil ||
			!sourceJSONEqual(refs[0], map[string]any{"name": "BOREALIS_DATABASE_URL", "valueFrom": map[string]any{"secretKeyRef": map[string]string{"name": "borealis-postgres-app", "key": "uri"}}}) {
			f.t.Fatal("initializer exceeded its projected-key or executable boundary")
		}
		msg, _ := json.Marshal(initialSQLReply{Request: initialDigest(f.req)})
		if f.execute != nil {
			msg = f.execute(arg)
		}
		cid := "containerd://" + strings.Repeat("a", 64)
		term := map[string]any{"containerID": cid, "finishedAt": time.Now().Format(time.RFC3339Nano), "reason": "Completed", "exitCode": 0, "message": string(msg)}
		status := map[string]any{"name": "action", "ready": false, "restartCount": 0, "containerID": cid, "image": c["image"], "imageID": c["image"], "state": map[string]any{"terminated": term}}
		f.pod["status"] = map[string]any{"phase": "Succeeded", "containerStatuses": []any{status}}
		f.job["status"] = map[string]any{"succeeded": 1, "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
		switch f.fault {
		case "credential changed after send":
			clusterSSHStorageMap(f.objects[initialAppPath], "metadata")["uid"] = newClusterUUID()
		case "lost response":
			return nil, io.ErrUnexpectedEOF
		case "replacement":
			uid := newClusterUUID()
			clusterSSHStorageMap(f.primary, "metadata")["uid"] = uid
			clusterSSHStorageMap(f.endpoint, "targetRef")["uid"] = uid
		case "wrong image":
			status["imageID"] = "unbound"
		case "receipt":
			term["message"] = "sensitive result"
		case "ongoing":
			clusterSSHStorageMap(job, "status")["terminating"] = 1
		case "restarted":
			status["restartCount"] = 1
		case "wrong pod":
			clusterSSHStorageMap(f.pod, "metadata")["uid"] = ""
		case "false exit":
			delete(term, "finishedAt")
		}
		return reply(201, job)
	}
	if r.Method == http.MethodGet {
		if path == initialAppPath {
			if r.Header.Get("Accept") != "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1" {
				f.t.Fatal("requested credential payload")
			}
			if f.fault == "credential denied" {
				return reply(403, "must not be retained")
			}
			if f.objects[path] == nil {
				return reply(404, map[string]any{"apiVersion": "v1", "kind": "Status", "status": "Failure", "code": 404, "reason": "NotFound", "details": map[string]string{"name": initialAppSecret, "kind": "secrets"}})
			}
		}
		if obj, ok := f.objects[path]; ok {
			return reply(200, obj)
		}
		if strings.HasPrefix(path, initialJobPath+"/") {
			if f.job == nil {
				return reply(404, map[string]any{"apiVersion": "v1", "kind": "Status", "status": "Failure", "code": 404, "reason": "NotFound",
					"details": map[string]any{"name": strings.TrimPrefix(path, initialJobPath+"/"), "kind": "jobs", "group": "batch"}})
			}
			f.observations++
			return reply(200, f.job)
		}
		if r.URL.Path == "/api/v1/namespaces/borealis/pods" && r.URL.Query().Get("labelSelector") == "batch.kubernetes.io/job-name=borealis-initial-db-"+strings.ReplaceAll(f.req.Nonce, "-", "") {
			pods := []any{}
			if f.fault == "pod denied" {
				return reply(403, "sensitive Pod observation")
			}
			if f.fault == "orphaned pod" {
				pods = append(pods, sshStorageObject("v1", "Pod", "borealis", "orphan"))
			}
			if f.pod != nil {
				pods = append(pods, f.pod)
			}
			if f.pod != nil && f.fault == "duplicate" {
				pods = append(pods, f.pod)
			}
			return reply(200, map[string]any{"apiVersion": "v1", "kind": "PodList", "metadata": map[string]any{}, "items": pods})
		}
	}
	f.t.Fatalf("unapproved initializer request %s %s", r.Method, path)
	return nil, io.EOF
}

func TestInitialCredential(t *testing.T) {
	if !protectedBuild {
		return
	}
	ctx := context.Background()
	authority := func(context.Context) error { return nil }
	for _, mode := range []string{"credential denied", "unowned", "wrong UID", "ambiguous owner", "terminating", "wrong database", "restore", "supplied source", "wrong role", "wrong manager", "full Secret", "credential changed before send", "credential changed after send"} {
		t.Run(mode, func(t *testing.T) {
			q := testSQLInspection()
			l, f := testSQLLauncher(t, q)
			f.fault = mode
			s := f.objects[initialAppPath]
			m := clusterSSHStorageMap(s, "metadata")
			label := clusterSSHStorageMap(m, "labels")
			refs := m["ownerReferences"].([]any)
			bootstrap := clusterSSHStorageMap(clusterSSHStorageMap(f.objects[clusterSSHStoragePostgresPath], "spec"), "bootstrap")
			switch mode {
			case "unowned":
				delete(m, "ownerReferences")
			case "wrong UID":
				refs[0].(map[string]any)["uid"] = newClusterUUID()
			case "ambiguous owner":
				m["ownerReferences"] = append(refs, refs[0])
			case "terminating":
				m["deletionTimestamp"] = "2026-12-30T00:00:00Z"
			case "wrong database":
				clusterSSHStorageMap(bootstrap, "initdb")["owner"] = "postgres"
			case "restore":
				bootstrap["recovery"] = map[string]any{}
			case "supplied source":
				clusterSSHStorageMap(bootstrap, "initdb")["secret"] = map[string]string{"name": initialAppSecret}
			case "wrong role":
				label["cnpg.io/userType"] = "superuser"
			case "wrong manager":
				label["app.kubernetes.io/managed-by"] = "foreign"
			case "full Secret":
				s["kind"] = "Secret"
				s["apiVersion"] = "v1"
				s["data"] = map[string]string{"uri": "withheld"}
			}
			_, err := l.run(ctx, q, authority)
			if mode == "credential changed after send" {
				if !errors.Is(err, clusterbootstrap.ErrMutationUnknown) || f.writes != 1 {
					t.Fatalf("lost credential binding: %v", err)
				}
			} else if err == nil || errors.Is(err, errInitialCredentialPending) || f.writes != 0 {
				t.Fatalf("credential conflict accepted or treated as ordinary delay: %v", err)
			}
		})
	}
	q := testSQLInspection()
	l, f := testSQLLauncher(t, q)
	s := f.objects[initialAppPath]
	if _, err := observeInitialCredential(ctx, l.kube, nil); err == nil {
		t.Fatal("would initialize with existing credential")
	}
	delete(f.objects, initialAppPath)
	if _, err := observeInitialCredential(ctx, l.kube, nil); err != nil {
		t.Fatal("positive absence rejected", err)
	}
	if _, err := l.run(ctx, q, authority); !errors.Is(err, errInitialCredentialPending) || f.dry != 0 {
		t.Fatal("absent credential authorized a Job", err)
	}
	f.objects[initialAppPath] = s
	clusterSSHStorageMap(s, "metadata")["resourceVersion"] = "13"
	if _, err := l.run(ctx, q, authority); !errors.Is(err, errInitialCredentialPending) || f.dry != 0 {
		t.Fatal("stale operator status authorized a Job", err)
	}
	versions := clusterSSHStorageMap(clusterSSHStorageMap(f.objects[clusterSSHStoragePostgresPath], "status"), "secretsResourceVersion")
	versions["applicationSecretVersion"] = "13"
	if _, err := l.run(ctx, q, authority); err != nil || f.writes != 1 {
		t.Fatal("failed to resume on current credential", err)
	}
	clusterSSHStorageMap(s, "metadata")["resourceVersion"] = "14"
	versions["applicationSecretVersion"] = "14"
	if _, err := l.run(ctx, q, authority); !errors.Is(err, clusterbootstrap.ErrMutationUnknown) || f.writes != 1 {
		t.Fatal("accepted stale Job receipt across rotation", err)
	}
	q.Nonce = newClusterUUID()
	f.req = q
	f.job, f.pod = nil, nil
	f.writes = 0
	if _, err := l.run(ctx, q, authority); err != nil || f.writes != 1 {
		t.Fatal("new independent observation did not bind refreshed credential", err)
	}
}

func TestInitialSQLJob(t *testing.T) {
	ctx := context.Background()
	current := func(context.Context) error { return nil }
	q := testSQLInspection()
	if !protectedBuild {
		l, f := testSQLLauncher(t, q)
		if _, err := l.run(ctx, q, current); err == nil || f.dry != 0 || f.writes != 0 {
			t.Fatal("default launcher enabled")
		}
		return
	}
	for _, fault := range []string{"success", "lost response", "pod denied", "orphaned pod", "denied", "admission expansion", "mount", "token", "wrong key", "sidecar", "interpolation", "expired at send", "absent after send", "wrong image", "replacement", "receipt", "ongoing", "restarted", "duplicate", "false exit", "wrong pod", "expired on receipt", "redirected service", "standby", "loopback", "stale endpoint", "mutable image", "unavailable service"} {
		t.Run(fault, func(t *testing.T) {
			q := testSQLInspection()
			if fault == "loopback" {
				q.Primary = "127.0.0.1"
			}
			l, f := testSQLLauncher(t, q)
			f.fault = fault
			switch fault {
			case "redirected service":
				clusterSSHStorageMap(f.service, "spec")["type"] = "ExternalName"
			case "standby":
				clusterSSHStorageMap(clusterSSHStorageMap(f.service, "spec"), "selector")["cnpg.io/instanceRole"] = "replica"
			case "stale endpoint":
				clusterSSHStorageMap(f.endpoint, "targetRef")["uid"] = newClusterUUID()
			case "mutable image":
				l.image = "borealis-engine/site-worker:local"
			case "unavailable service":
				f.objects[initialRWServicePath] = nil
			}
			check := func(context.Context) error {
				if fault == "expired at send" && f.dry > 0 || fault == "expired on receipt" && f.writes > 0 {
					return clusterbootstrap.ErrSessionAuthority
				}
				return nil
			}
			// The caller may require a pre-observed primary or let the
			// authenticated service and its target select the actual IP.
			if fault == "lost response" {
				q.Primary = ""
			}
			got, err := l.run(ctx, q, check)
			switch fault {
			case "redirected service", "stale endpoint":
				if !errors.Is(err, clusterbootstrap.FirstSQLRoute) {
					t.Fatal("missing route diagnostic", err)
				}
			case "denied", "admission expansion":
				if !errors.Is(err, clusterbootstrap.FirstSQLAdmission) {
					t.Fatal("missing admission diagnostic", err)
				}
			}
			switch fault {
			case "success", "lost response":
				if err != nil || got.Request != initialDigest(f.req) || f.writes != 1 || f.observations != 1 || f.dry != 1 {
					t.Fatalf("readback %v %d %d %d", err, f.writes, f.observations, f.dry)
				}
				again, e := l.run(ctx, q, current)
				if e != nil || again != got || f.writes != 1 || f.observations != 2 || f.dry != 1 {
					t.Fatalf("adopt: %v", e)
				}
			case "orphaned pod", "pod denied":
				if !errors.Is(err, clusterbootstrap.ErrMutationUnknown) || f.writes != 0 || f.dry != 0 {
					t.Fatalf("unverified Pod state allowed a mutation: %v", err)
				}
			case "absent after send", "wrong image", "replacement", "receipt", "ongoing", "restarted", "duplicate", "false exit", "wrong pod", "expired on receipt":
				if !errors.Is(err, clusterbootstrap.ErrMutationUnknown) || f.writes != 1 {
					t.Fatalf("effect escaped reconciliation: %v", err)
				}
			default:
				if err == nil || f.writes != 0 {
					t.Fatalf("unsafe admission reached %d sends: %v", f.writes, err)
				}
			}
			if err != nil && strings.Contains(err.Error(), "sensitive") {
				t.Fatal("response body escaped")
			}
		})
	}
}

func TestInitialSQLInventoryLabels(t *testing.T) {
	if !protectedBuild {
		return
	}
	ctx := context.Background()
	const app = "app.kubernetes.io/name"
	const marker = "borealis.io/initial-read-only"
	current := func(context.Context) error { return nil }
	mutation := func() initialSQLRequest {
		q := testSQLInspection()
		q.Action, q.Projection = initialSQLClosure, newClusterUUID()
		return q
	}
	for _, mode := range []string{"job app", "template app", "job selector", "template selector"} {
		t.Run("admission/"+mode, func(t *testing.T) {
			q := mutation()
			l, f := testSQLLauncher(t, q)
			f.fault = mode
			if _, err := l.run(ctx, q, current); !errors.Is(err, clusterbootstrap.FirstSQLAdmission) || f.dry != 1 || f.writes != 0 {
				t.Fatalf("unexpected admission %v, writes %d", err, f.writes)
			}
		})
	}
	for _, readOnly := range []bool{false, true} {
		q := mutation()
		if readOnly {
			q = testSQLInspection()
		}
		t.Run(q.Action, func(t *testing.T) {
			l, f := testSQLLauncher(t, q)
			f.fault = "lost response"
			receipt, err := l.run(ctx, q, current)
			if err != nil || receipt.Request != initialDigest(q) || f.writes != 1 {
				t.Fatal("lost response", err)
			}
			template := clusterSSHStorageMap(clusterSSHStorageMap(f.job, "spec"), "template")
			for name, obj := range map[string]map[string]any{"job": f.job, "template": template, "pod": f.pod} {
				t.Run(name, func(t *testing.T) {
					labels := clusterSSHStorageMap(clusterSSHStorageMap(obj, "metadata"), "labels")
					_, marked := labels[marker]
					if labels[app] != "borealis-initial-db" || marked != readOnly || marked && labels[marker] != "true" {
						t.Fatal("incorrect inventory class")
					}
					labels["example.org/extra"] = "unrelated"
					check := func() {
						t.Helper()
						if _, err := l.run(ctx, q, current); !errors.Is(err, clusterbootstrap.ErrMutationUnknown) || f.writes != 1 || f.dry != 1 {
							t.Fatal("accepted changed initializer inventory or resubmitted", err)
						}
					}
					delete(labels, app)
					check()
					labels[app] = "borealis-initial-db"
					if readOnly {
						delete(labels, marker)
					} else {
						labels[marker] = "true"
					}
					check()
					if readOnly {
						labels[marker] = "true"
					} else {
						delete(labels, marker)
					}
					if again, err := l.run(ctx, q, current); err != nil || again != receipt || f.writes != 1 || f.dry != 1 {
						t.Fatal("matching readback", err)
					}
				})
			}
		})
	}
}
