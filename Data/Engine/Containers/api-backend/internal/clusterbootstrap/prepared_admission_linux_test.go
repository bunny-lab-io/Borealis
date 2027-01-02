package clusterbootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreparedRuntimeManifestPublicationCustody(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, prejoinImageManifest)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	content := []byte("authenticated manifest")
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	receipt := PrejoinPreparationReceipt{RuntimeManifestSHA256: preparationReceiptHash(string(content))}
	if err := receipt.VerifyRuntimeManifest(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	if (PrejoinPreparationReceipt{}).VerifyRuntimeManifest(t.Context(), root) == nil {
		t.Fatal("legacy receipt selected an unbound manifest")
	}
	if err := os.WriteFile(path, []byte("changed manifest bytes"), 0600); err != nil || receipt.VerifyRuntimeManifest(t.Context(), root) == nil {
		t.Fatal("substituted file", err)
	}
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(path), 0777); err != nil || receipt.VerifyRuntimeManifest(t.Context(), root) == nil {
		t.Fatal("writable parent", err)
	}
}

func preparedAdmissionJournalFixture(t *testing.T, request PreparedAdmissionRequest) (string, mutationState) {
	t.Helper()
	root := mutationTempDir(t)
	s := mutationState{Version: 2, Owner: request.Expected.Target, Source: request.Expected.Source, Steps: map[string]mutationRecord{}, History: []mutationPastAttempt{}}
	for _, step := range request.Receipt.Steps {
		s.Steps[step.Step] = mutationRecord{Binding: s.Owner, Executor: testMutationExecutor(strings.Repeat("a", 64)), InputSHA256: step.InputSHA256, ResultSHA256: step.ResultSHA256, State: "applied"}
	}
	if !s.valid() {
		t.Fatal("invalid fixture journal")
	}
	raw, _ := json.Marshal(s)
	if os.WriteFile(filepath.Join(root, mutationJournalName), raw, 0600) != nil || os.WriteFile(filepath.Join(root, "mutation.lock"), nil, 0600) != nil {
		t.Fatal("write fixture")
	}
	return root, s
}

func TestPreparedAdmissionJournal(t *testing.T) {
	for _, mode := range []string{"valid", "missing lock", "missing journal", "intent", "missing step", "receipt drift", "wrong owner", "wrong source", "unsafe mode", "symlink", "late journal", "late lock", "late cancel", "swallowed check", "callback error", "caller alias"} {
		t.Run(mode, func(t *testing.T) {
			request := preparedAdmissionFixture(t)
			path, state := preparedAdmissionJournalFixture(t, request)
			journal := filepath.Join(path, mutationJournalName)
			write := func() {
				raw, _ := json.Marshal(state)
				if os.WriteFile(journal, raw, 0600) != nil {
					t.Fatal("write")
				}
			}
			switch mode {
			case "missing lock":
				_ = os.Remove(filepath.Join(path, "mutation.lock"))
			case "missing journal":
				_ = os.Remove(journal)
			case "intent":
				step := state.Steps["activate_identity"]
				step.State = "intent"
				step.ResultSHA256 = ""
				state.Steps["activate_identity"] = step
				write()
			case "missing step":
				delete(state.Steps, "activate_identity")
				write()
			case "receipt drift":
				step := state.Steps["install_identity"]
				step.ResultSHA256 = strings.Repeat("b", 64)
				state.Steps["install_identity"] = step
				write()
			case "wrong owner":
				request.Expected.Target.Generation++
				request.Receipt.ExpectedSHA256 = preparationReceiptDigest(request.Expected)
			case "wrong source":
				state.Source.SourceSHA = strings.Repeat("b", 40)
				write()
			case "unsafe mode":
				_ = os.Chmod(journal, 0644)
			case "symlink":
				_ = os.Rename(journal, journal+"-old")
				_ = os.Symlink(journal+"-old", journal)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			var escaped func(context.Context) error
			err := WithPreparedAdmissionJournal(ctx, path, request, func(check func(context.Context) error) error {
				calls++
				escaped = check
				if err := WithPreparedAdmissionJournal(ctx, path, request, func(func(context.Context) error) error { t.Fatal("nested lock acquired"); return nil }); !errors.Is(err, ErrMutationBusy) {
					t.Fatal("missing exclusive lock", err)
				}
				switch mode {
				case "late journal":
					_ = os.Rename(journal, journal+"-old")
					write()
				case "late lock":
					_ = os.Rename(filepath.Join(path, "mutation.lock"), filepath.Join(path, "old.lock"))
					_ = os.WriteFile(filepath.Join(path, "mutation.lock"), nil, 0600)
				case "late cancel":
					cancel()
				case "swallowed check":
					bad, stop := context.WithCancel(ctx)
					stop()
					_ = check(bad)
				case "callback error":
					return errors.New("action failed")
				case "caller alias":
					request.Expected.PeerAddresses[0] = "192.168.3.99"
				}
				return nil
			})
			want := mode == "valid" || mode == "caller alias"
			if (err == nil) != want {
				t.Fatal("journal result", err)
			}
			if escaped != nil && escaped(context.Background()) == nil {
				t.Fatal("escaped check accepted")
			}
			if !want && !strings.HasPrefix(mode, "late ") && mode != "swallowed check" && mode != "callback error" && calls != 0 {
				t.Fatal("action before complete journal")
			}
			if mode == "missing lock" {
				if _, err := os.Stat(filepath.Join(path, "mutation.lock")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("created lock")
				}
			}
			if mode == "valid" {
				got := readMutationFixture(t, path)
				raw, _ := json.Marshal(got)
				before, _ := json.Marshal(state)
				if string(raw) != string(before) {
					t.Fatal("journal mutated")
				}
			}
		})
	}
}

func TestPreparedEnvironmentBoundToPublication(t *testing.T) {
	if !PrivateInitialization || IsPairExecutor() {
		t.Skip("private joined target")
	}
	e, settings := preparationFixture()
	digest := strings.Repeat("e", 64)
	b := developmentBinding{Schema: 2, Channel: "development", Platform: "linux-amd64", Repository: e.Source.Repository, Source: e.Source.SourceSHA, Tree: strings.Repeat("a", 40), Manifest: digest, Inventories: map[string]string{}}
	for _, name := range []string{"bootstrap", "image", "k3s", "host_package", "external"} {
		b.Inventories[name] = digest
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	e.Source.Development = string(raw)
	e.Source.AllowQualification = false
	e.Source.Release = "dev-" + developmentHash(raw)
	settings["BOREALIS_ENGINE_NETWORK_MODE"] = "local"
	settings["BOREALIS_AGENT_ENGINE_CA_PEM_B64"] = preparationTestCA(t, true, false)
	settings["BOREALIS_DB_SSLMODE"] = "require"
	settings["TZ"] = "America/Denver"
	for _, svc := range preparationServices {
		settings["BOREALIS_"+svc+"_PIDS_LIMIT"] = "512"
	}
	settings["BOREALIS_SITE_WORKER_MEMORY_LIMIT"] = "512m"
	settings["BOREALIS_SITE_WORKER_CPU_LIMIT"] = "1"
	delete(settings, "POSTGRES_PASSWORD")
	delete(settings, "BOREALIS_DATABASE_URL")
	c, err := NewPreparationConfiguration(e, settings)
	if err != nil {
		t.Fatal(err)
	}
	data, err := c.Environment()
	if err != nil {
		t.Fatal(err)
	}
	p := PreparationInputs{configuration: c, bundle: &Bundle{asset: assetIdentity{SHA256: digest}}}
	j := MutationJournal{}
	j.state.Owner = e.Target
	j.state.Source = e.Source
	input, err := p.sourcePublicationInput(&j)
	if err != nil {
		t.Fatal(err)
	}
	q := PreparedAdmissionRequest{Expected: e}
	q.Receipt.Steps[0] = PreparationStepReceipt{Step: "stage_source", InputSHA256: input, ResultSHA256: input}
	dir := t.TempDir()
	node := filepath.Join(dir, "opt/Borealis")
	if err = os.MkdirAll(node, 0755); err != nil {
		t.Fatal(err)
	}
	if err = seedPreparationEnvironment(t.Context(), node, data, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	verify := func(archive string) error { return q.VerifyPreparedEnvironment(t.Context(), root, archive) }
	if err = verify(digest); err != nil {
		t.Fatal("intact publication", err)
	}
	if verify(strings.Repeat("a", 64)) == nil {
		t.Fatal("changed bundle")
	}
	for _, file := range []string{"runtime.env", "compose.env"} {
		path := filepath.Join(node, "Engine/Deploy", file)
		for _, value := range []string{strings.Replace(string(data), e.Target.Hostname, "other", 1), strings.Replace(string(data), e.PeerAddresses[0]+"/32", "", 1), string(data) + "POSTGRES_PASSWORD=forbidden\n", string(data) + "BOREALIS_DB_SSLMODE=require\n"} {
			if err = os.WriteFile(path, []byte(value), 0600); err != nil || verify(digest) == nil {
				t.Fatal("unverified settings accepted", file, err)
			}
		}
		if err = os.WriteFile(path, data, 0600); err != nil || verify(digest) != nil {
			t.Fatal("recovered settings", err)
		}
	}
	q.Receipt.Steps[0].ResultSHA256 = strings.Repeat("b", 64)
	if verify(digest) == nil {
		t.Fatal("unsettled publication")
	}
}
