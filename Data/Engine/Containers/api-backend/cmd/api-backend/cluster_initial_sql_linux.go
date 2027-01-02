package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// These are single-purpose requests from the original host, not SQL delegated
// to an application caller. The launcher authenticates the action under the
// native lock. No secret, raw journal, or caller-selected URL is on the wire.
const (
	initialSQLInspect  = "inspect"
	initialSQLSchema   = "schema"
	initialSQLMember   = "member"
	initialSQLSeed     = "seed"
	initialSQLClosure  = "closure"
	initialSQLPublish  = "origin"
	initialSQLReadback = "readback"
	initialSQLTenure   = "tenure"
	initialSQLComplete = "complete"
)

type initialSQLRequest struct {
	Action, Nonce, Primary string
	Attempt, Expires       int64
	Intent                 initialIntent
	Development            string `json:",omitempty"`
	Member                 topologyMember
	Storage                firstDatabase
	Before                 *bootstrapObservation            `json:",omitempty"`
	OS                     string                           `json:",omitempty"`
	Projection             string                           `json:",omitempty"`
	Published              bool                             `json:",omitempty"`
	Authority              *initialAuthority                `json:",omitempty"`
	Controller             *clusterbootstrap.InitialRequest `json:",omitempty"`
	Ready                  string                           `json:",omitempty"`
	Lease                  int64                            `json:",omitempty"`
	Window                 int64                            `json:",omitempty"`
	Serving                *map[string]int64                `json:",omitempty"`
	Probes                 map[string]string                `json:",omitempty"`
}

// Only a digest of the immutable provenance is returned. A completion is
// historical evidence, never an execution grant.
type initialSQLReply struct {
	Request    string
	Schema     observedResource `json:",omitempty"`
	Migration  string           `json:",omitempty"`
	Member     observedResource `json:",omitempty"`
	Enabled    bool             `json:",omitempty"`
	Census     bool             `json:",omitempty"`
	Completion string           `json:",omitempty"`
	Lease      int64            `json:",omitempty"`
	// Local only. Bound by Request and the launcher's independent RW route.
	primaryIP string
}

// Resolve the compact identity only on the trusted producer. The helper
// verifies its release hash, repository, revision and manifest locally, with
// no additional mounts, credential audience or deployment authority.
func initialDevelopmentIdentity(intent initialIntent) string {
	if !clusterSnapshotReleaseRE.MatchString(intent.Release) {
		return ""
	}
	return clusterBaselineExpected(intent.Release, intent.Seed.SourceSHA).Development
}
func initialReleaseBound(i initialIntent, identity string) bool {
	if clusterSnapshotReleaseRE.MatchString(i.Release) {
		e := clusterbootstrap.Expected{Repository: clusterGitHubRepo(), Release: i.Release, SourceSHA: i.Seed.SourceSHA, Development: identity}
		return e.BindsDevelopmentManifest(i.ManifestDigest)
	}
	return identity == "" && !strings.HasPrefix(i.Release, "dev-") && validClusterBaselineRelease(i.Release, i.Seed.SourceSHA)
}

// A delayed completion first reads the immutable outcome. Only if the
// installation is still pending may that same read observe the holder.
func (q initialSQLRequest) tenureRead() bool {
	return q.Action == initialSQLTenure || q.Action == initialSQLReadback && q.Controller != nil
}

func (q initialSQLRequest) valid(now time.Time) bool {
	m, s, d := q.Member, q.Intent.Seed, q.Storage
	addr, err := netip.ParseAddr(q.Primary)
	machine, e := hex.DecodeString(s.MachineID)
	if err != nil || !addr.Is4() || addr.IsUnspecified() || addr.IsMulticast() || addr.String() != q.Primary ||
		q.Attempt != 1 || q.Expires <= now.Unix() || q.Expires > now.Unix()+25 ||
		!q.Intent.Valid() || !initialReleaseBound(q.Intent, q.Development) ||
		e != nil || len(machine) != 16 || hex.EncodeToString(machine) != s.MachineID ||
		m.NodeID != s.OriginalNodeID || m.MachineID != s.MachineID || !clusterSSHStorageName(m.Name) ||
		m.VoterID == 0 || len(validateClusterIP("node", m.Address)) != 0 ||
		d.SystemID == 0 || d.NodeID != m.NodeID || !clusterSSHStorageName(d.VolumeHandle) {
		return false
	}
	seen := map[string]bool{}
	for _, id := range []string{q.Nonce, s.OperationID, s.ClusterID, m.NodeID, m.UID, d.ClusterUID, d.ClaimUID, d.PVUID, d.VolumeUID} {
		if !vipScopeUUID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	if q.Action != initialSQLSeed && q.Action != initialSQLSchema && (q.Before != nil || q.OS != "") ||
		q.Action != initialSQLClosure && (q.Projection != "" || q.Published) ||
		q.Action != initialSQLComplete && (q.Ready != "" || q.Probes != nil || q.Lease != 0) ||
		!q.tenureRead() && q.Action != initialSQLComplete && q.Controller != nil {
		return false
	}
	if q.Serving != nil {
		if !q.tenureRead() && q.Action != initialSQLComplete || q.Window < 60 || q.Window > 3600 || *q.Serving == nil || len(*q.Serving) > clusterSSHSiteWorkerLimit {
			return false
		}
		for uid, gen := range *q.Serving {
			if !vipScopeUUID(uid) || gen <= 0 {
				return false
			}
		}
	} else if q.Window != 0 || q.Action == initialSQLComplete {
		return false
	}
	a := q.Authority
	switch q.Action {
	case initialSQLInspect, initialSQLMember:
		return a == nil
	case initialSQLSchema:
		return a == nil && q.schemaApproved() && vipScopeUUID(q.Before.KubeSystemUID) && !seen[q.Before.KubeSystemUID]
	case initialSQLSeed:
		b := q.Before
		return a == nil && b != nil && b.First == d && b.Receipt.Seed == s && b.Receipt.Action == bootstrapHold &&
			vipScopeUUID(b.KubeSystemUID) && !seen[b.KubeSystemUID] && nextBootstrapStep(*b).Action == bootstrapSeedSQL &&
			(q.OS == "Ubuntu 24.04" || q.OS == "Ubuntu 26.04")
	case initialSQLClosure:
		return a == nil && vipScopeUUID(q.Projection) && !seen[q.Projection]
	case initialSQLPublish, initialSQLReadback, initialSQLTenure, initialSQLComplete:
		if a == nil || !a.validWithIdentity(q.Development) || a.initialIntent != q.Intent || a.Member != m || a.Storage != d || a.Origin != q.origin(a.Origin.Projection) {
			return false
		}
	default:
		return false
	}
	if q.Action == initialSQLPublish || q.Action == initialSQLReadback && q.Controller == nil {
		return true
	}
	c := q.Controller
	if c == nil || c.Nonce == q.Nonce || !c.Valid(now) || c.Expires < q.Expires*1000 || c.Binding != initialDigest(*a) || c.Node != m.Name || c.Deployment != a.Deployment || c.Revision != "" {
		return false
	}
	if q.Action == initialSQLReadback {
		return c.Action == clusterbootstrap.CompleteInitial && q.Serving != nil && len(*q.Serving) == 0 && q.Intent.SchemaDigest == clusterbootstrap.InitialSchemaDigest()
	}
	if q.Action == initialSQLTenure {
		return c.Action == clusterbootstrap.ClaimInitial || c.Action == clusterbootstrap.CompleteInitial
	}
	return c.Action == clusterbootstrap.CompleteInitial && q.Lease >= q.Expires && clusterBootstrapDigestPattern.MatchString(q.Ready) &&
		len(q.Probes) == 9 && clusterProbeSetHealthy(q.probeSet())
}

func (q initialSQLRequest) probeSet() map[string]any {
	probes := make(map[string]any, len(q.Probes))
	for k, v := range q.Probes {
		if v != "passed" && v != "healthy" {
			return nil
		}
		probes[k] = v
	}
	return probes
}
func (q initialSQLRequest) origin(projection string) expansionFence {
	s := q.Intent.Seed
	return expansionFence{Installation: s.ClusterID, Projection: projection, Database: q.Storage.ClusterUID, Operation: s.OperationID, Epoch: 1, System: q.Storage.SystemID}
}

func decodeInitialSQLReply(raw []byte, q initialSQLRequest) (initialSQLReply, error) {
	var r initialSQLReply
	if len(raw) > 2048 || json.Unmarshal(raw, &r) != nil || r.Request != initialDigest(q) || !q.valid(time.Now()) {
		return initialSQLReply{}, errBootstrapPassive
	}
	enc, _ := json.Marshal(r)
	if !bytes.Equal(raw, enc) {
		return initialSQLReply{}, errBootstrapPassive
	}
	expected := initialSQLReply{Request: r.Request}
	switch q.Action {
	case initialSQLSchema, initialSQLInspect:
		if q.Intent.SchemaDigest == clusterbootstrap.InitialSchemaDigest() {
			switch {
			case q.Action == initialSQLInspect && r.Schema == observationAbsent:
				expected.Schema, expected.Member = observationAbsent, observationAbsent
			case r.Schema == observationPresent && (r.Member == observationAbsent || q.Action == initialSQLInspect && r.Member == observationPresent):
				expected.Schema, expected.Member, expected.Migration = observationPresent, r.Member, q.migrationDigest()
			default:
				return initialSQLReply{}, errBootstrapPassive
			}
		}
	case initialSQLSeed:
		expected.Member = observationPresent
	case initialSQLMember:
		if r.Member != observationPresent && r.Member != observationAbsent {
			return initialSQLReply{}, errBootstrapPassive
		}
		expected.Member = r.Member
	case initialSQLReadback:
		if r.Enabled && clusterBootstrapDigestPattern.MatchString(r.Completion) {
			expected.Enabled = true
			expected.Completion = r.Completion
			break
		}
		if q.Controller == nil {
			break
		}
		fallthrough
	case initialSQLTenure:
		if r.Lease <= time.Now().Unix() || r.Lease > time.Now().Unix()+20 {
			return initialSQLReply{}, errBootstrapPassive
		}
		if q.Intent.SchemaDigest == clusterbootstrap.InitialSchemaDigest() {
			expected.Member, expected.Schema, expected.Migration = observationPresent, observationPresent, q.migrationDigest()
		}
		expected.Lease = r.Lease
		expected.Census = q.Serving != nil && r.Census
	case initialSQLComplete:
		expected.Enabled = true
		expected.Completion = q.Ready
	}
	if r != expected {
		return initialSQLReply{}, errBootstrapPassive
	}
	if q.Action == initialSQLReadback && r.Lease != 0 {
		r.primaryIP = q.Primary
	}
	return r, nil
}

// Retain the irreversible seed binding inside the original cluster record.
// This digest records provenance, never permission to retry a missing effect.
func (q initialSQLRequest) seedDigest() string {
	return initialDigest([]any{q.Intent, q.Member, q.Storage})
}

// Retain only a fixed failure stage in the terminated container status.
// These are diagnostics, never a receipt or permission to resubmit a Job.
type initialSQLRejection int

const (
	initialDBRequest        initialSQLRejection = 20
	initialDBConnect        initialSQLRejection = 21
	initialDBPrimary        initialSQLRejection = 22
	initialDBMembershipLock initialSQLRejection = 23
	initialDBSchema         initialSQLRejection = 24
	initialDBTenure         initialSQLRejection = 25
	initialDBCensus         initialSQLRejection = 26
	initialDBUnknownCommit  initialSQLRejection = 27
	initialDBPublication    initialSQLRejection = 28
)

func (r initialSQLRejection) Error() string { return errBootstrapPassive.Error() }
func (r initialSQLRejection) Unwrap() error { return errBootstrapPassive }

func (q initialSQLRequest) run(ctx context.Context, db *sql.DB) (initialSQLReply, error) {
	bad := func() (initialSQLReply, error) { return initialSQLReply{}, errBootstrapPassive }
	if !protectedBuild || db == nil || !q.valid(time.Now()) {
		return initialSQLReply{}, initialDBRequest
	}
	ctx, stop := context.WithDeadline(ctx, time.Unix(q.Expires, 0))
	defer stop()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return initialSQLReply{}, initialDBConnect
	}
	defer tx.Rollback()
	current := func() bool {
		var ok bool
		return ctx.Err() == nil && tx.QueryRowContext(ctx, `SELECT inet_server_addr()=$1::inet AND inet_server_port()=5432 AND
   extract(epoch FROM clock_timestamp()) < $2 AND session_user='borealis' AND current_user=session_user AND
   r.rolcanlogin AND r.rolinherit AND NOT (r.rolsuper OR r.rolcreatedb OR r.rolcreaterole OR r.rolreplication OR r.rolbypassrls)
   FROM pg_catalog.pg_database d JOIN pg_catalog.pg_roles r ON r.oid=d.datdba
   WHERE d.datname=current_database() AND r.rolname=current_user`, q.Primary, q.Expires).Scan(&ok) == nil && ok
	}
	if !current() || !initialRWMatches(ctx, tx, q.Storage.SystemID) {
		return initialSQLReply{}, initialDBPrimary
	}
	r := initialSQLReply{Request: initialDigest(q)}
	if q.Action == initialSQLSchema || (q.Action == initialSQLInspect || q.Action == initialSQLSeed) && q.Intent.SchemaDigest == clusterbootstrap.InitialSchemaDigest() {
		var schema initialSQLReply
		created, e := q.reconcileSchema(ctx, tx, &schema)
		if e != nil || !current() || !q.valid(time.Now()) {
			return initialSQLReply{}, initialDBSchema
		}
		if q.Action != initialSQLSeed {
			schema.Request = r.Request
			if !created {
				return schema, tx.Rollback()
			}
			if commitExpansion(tx) != nil {
				return initialSQLReply{}, clusterbootstrap.ErrMutationUnknown
			}
			return schema, nil
		}
	} else if q.Action == initialSQLInspect {
		return r, tx.Rollback()
	}
	// Match the durable generation in the same transaction as any change.
	// Acquire the stronger lock up front for writes to prevent duplicate Jobs
	// from both observing a vacant slot or upgrading shared locks.
	s := q.Intent.Seed
	// Member, readback and tenure can only observe and roll back. Let
	// them overlap the controller's SHARE lock, never a membership write.
	lock := lockInitialSeed
	if q.Action == initialSQLMember || q.Action == initialSQLReadback || q.Action == initialSQLTenure {
		lock = lockInitialMembership
	}
	if lock(ctx, tx) != nil {
		return initialSQLReply{}, initialDBMembershipLock
	}
	var enabled bool
	var seed, origin, complete, drain sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT enabled=1,config_json::jsonb->>'initial_seed',config_json::jsonb->>'initial_origin',
    config_json::jsonb->>'initial_completion',config_json::jsonb->>'expansion_drain' FROM engine.cluster_state
    WHERE id=1 AND cluster_id=$1`, s.ClusterID).Scan(&enabled, &seed, &origin, &complete, &drain)
	absent := errors.Is(err, sql.ErrNoRows)
	if absent {
		if q.Action != initialSQLMember && q.Action != initialSQLSeed {
			return bad()
		}
	} else if err != nil || seed.String != q.seedDigest() || enabled != complete.Valid {
		return bad()
	}
	if enabled {
		if q.Authority == nil || origin.String != expansionWire(*q.Authority) || (q.Action != initialSQLReadback && q.Action != initialSQLComplete) ||
			!clusterBootstrapDigestPattern.MatchString(complete.String) || q.Action == initialSQLComplete && q.Ready != complete.String {
			return bad()
		}
		r.Enabled, r.Completion = true, complete.String
		return r, tx.Rollback()
	}
	var observed observedResource
	if q.tenureRead() && q.Intent.SchemaDigest == clusterbootstrap.InitialSchemaDigest() {
		// The schema reader also verifies pending membership. It must never
		// be run against an already enabled (settled) installation.
		created, e := q.reconcileSchema(ctx, tx, &r)
		if e != nil || created || absent || r.Member != observationPresent || r.Schema != observationPresent ||
			r.Migration != q.migrationDigest() || !current() || !q.valid(time.Now()) {
			return initialSQLReply{}, initialDBSchema
		}
		observed = r.Member
	} else {
		observed, err = observeInitialMember(ctx, tx, s, q.Member, q.Intent.Release)
		if err != nil || absent != (observed == observationAbsent) {
			return bad()
		}
	}
	switch q.Action {
	case initialSQLMember:
		r.Member = observed
		return r, tx.Rollback()
	case initialSQLSeed:
		if !absent && (origin.Valid || drain.Valid) {
			return bad()
		}
		if absent {
			if seedInitialMember(ctx, tx, *q.Before, q.Member, q.Intent.Release, "amd64", q.OS, time.Now()) != nil {
				return bad()
			}
			var got string
			if tx.QueryRowContext(ctx, `UPDATE engine.cluster_state SET config_json=jsonb_set(config_json::jsonb,
   '{initial_seed}',to_jsonb($1::text),true)::text WHERE id=1 AND enabled=0 AND cluster_id=$2
   AND NOT(config_json::jsonb ? 'initial_seed') RETURNING config_json::jsonb->>'initial_seed'`, q.seedDigest(), s.ClusterID).Scan(&got) != nil || got != q.seedDigest() {
				return bad()
			}
		}
		r.Member = observationPresent
	case initialSQLClosure:
		if origin.Valid || seedExpansionReceipt(ctx, tx, q.origin(q.Projection), s, q.Published) != nil {
			return bad()
		}
	case initialSQLPublish:
		if saveInitialAuthorityTx(ctx, tx, *q.Authority, func(context.Context) error { return ctx.Err() }) != nil {
			return bad()
		}
	default:
		a := q.Authority
		if a == nil || origin.String != expansionWire(*a) || drain.String != expansionWire(a.Origin) {
			return bad()
		}
		if q.Serving != nil {
			inventory := initialRead{WorkerInventory: true, NodeName: q.Member.Name, Serving: *q.Serving}
			inventory.Sites, err = readClusterSSHWorkerCensus(ctx, tx, q.Window)
			if err != nil {
				return initialSQLReply{}, initialDBCensus
			}
			inventory.Routes, err = readClusterSSHCurrentWorkerRoutes(ctx, tx)
			matched := err == nil && inventory.servingSites()
			if q.tenureRead() {
				// A late Worker holds readiness only. Do not withhold the
				// restricted broker observations needed for its convergence.
				r.Census = matched
			} else if !matched {
				return initialSQLReply{}, initialDBCensus
			}
		}
		switch q.Action {
		case initialSQLReadback:
			if q.Controller == nil {
				return r, tx.Rollback()
			}
			fallthrough
		case initialSQLTenure:
			// Only the existing pending controller acquires a lease. The native
			// attestor may verify it, never issue or extend it on a delayed request.
			exp, e := pendingMemberLease(ctx, tx, s, q.Intent.Release, q.Member, q.Controller.Holder, false)
			if e != nil {
				return initialSQLReply{}, initialDBTenure
			}
			r.Lease = exp.Unix()
			return r, tx.Rollback()
		case initialSQLComplete:
			if a.persistCompletion(ctx, tx, q.Ready, q.Development) != nil || finishInitialMembership(ctx, tx, s, q.Intent.Release, q.Member, q.Controller.Holder, time.Unix(q.Lease, 0), a.Origin, q.probeSet()) != nil {
				return bad()
			}
			r.Enabled, r.Completion = true, q.Ready
		default:
			return bad()
		}
	}
	if !current() || !q.valid(time.Now()) {
		return initialSQLReply{}, initialDBRequest
	}
	if commitExpansion(tx) != nil {
		return initialSQLReply{}, clusterbootstrap.ErrMutationUnknown
	}
	return r, nil
}

func decodeInitialSQLRequest(input string) (initialSQLRequest, error) {
	var q initialSQLRequest
	if len(input) > 32<<10 {
		return q, errBootstrapPassive
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(input)
	if err != nil || base64.RawURLEncoding.EncodeToString(raw) != input || json.Unmarshal(raw, &q) != nil || !q.valid(time.Now()) {
		return initialSQLRequest{}, errBootstrapPassive
	}
	canonical, _ := json.Marshal(q)
	if !bytes.Equal(raw, canonical) {
		return initialSQLRequest{}, errBootstrapPassive
	}
	return q, nil
}

// Match the projected key, not arbitrary libpq syntax. In particular, query
// parameters cannot replace the host, endpoint, role, credentials or options.
func initialSQLRouteURL(raw string) (string, error) {
	if len(raw) > 4096 || strings.ContainsAny(raw, "\r\n\t#") {
		return "", errBootstrapPassive
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil || u.User.Username() != "borealis" || u.Scheme != "postgresql" || u.Path != "/borealis" || u.RawPath != "" || u.Fragment != "" || u.ForceQuery {
		return "", errBootstrapPassive
	}
	pass, ok := u.User.Password()
	if !ok || pass == "" || strings.ContainsAny(pass, "\x00\r\n") {
		return "", errBootstrapPassive
	}
	// CNPG 1.30.3 emits the exact namespaced host and port under uri.
	// Do not accept the fqdn-uri key or a namespace-relative service alias.
	if u.Host != initialRWService+".borealis:5432" || u.String() != raw {
		return "", errBootstrapPassive
	}
	switch u.RawQuery {
	case "":
		u.RawQuery = "sslmode=require"
	case "sslmode=require", "sslmode=verify-ca", "sslmode=verify-full":
	default:
		return "", errBootstrapPassive
	}
	return u.String(), nil
}
