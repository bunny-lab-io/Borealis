package main

import (
	"context"
	"database/sql"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// The only new mutation is the in-image fresh recipe. Require the journal's
// pre-seal decision with the exact observed CNPG and storage under custody.
// Neither an empty catalog nor a private release alone grants that decision.
func (q initialSQLRequest) schemaApproved() bool {
	o := q.Before
	return o != nil && q.Intent.Seed.Generation == 1 && q.Development != "" && q.Intent.SchemaDigest == clusterbootstrap.InitialSchemaDigest() &&
		q.OS == "" && !o.Sealed && o.Claim == observationAbsent && o.Claimed == (bootstrapDecision{}) &&
		o.HostLocked && o.OriginalHostVerified && o.Origin.Valid() && o.Origin.Intent == q.Intent.Seed &&
		o.Receipt == (bootstrapDecision{Seed: q.Intent.Seed, KubeSystemUID: o.KubeSystemUID, DatabaseUID: q.Storage.ClusterUID}) &&
		o.Database == (bootstrapObject{observationPresent, q.Intent.Seed, q.Storage.ClusterUID, true}) &&
		o.Projection == (bootstrapObject{Read: observationAbsent}) &&
		o.First == q.Storage && o.Live.storageMatches(q.Storage, o.Receipt) && !o.Live.SchemaVerified &&
		o.Live.PositiveVacancy && o.SQL == observationAbsent && o.SQLSeed == (installationSeed{}) && o.SQLDatabaseUID == ""
}

func (q initialSQLRequest) migrationDigest() string {
	return initialDigest([]string{"initial-expand", q.seedDigest()})
}

// One transaction across every CREATE, migration, policy seed, expand receipt
// and installation binding. The advisory lock also serializes observations of
// *absence*, before there's a relation on which to take a PostgreSQL lock.
// It is not a runtime lease. A contender reconciles against a fresh snapshot.
func (q initialSQLRequest) reconcileSchema(ctx context.Context, tx *sql.Tx, r *initialSQLReply) (created bool, err error) {
	ddl, readback, expected := clusterbootstrap.InitialSchemaPlan(q.Intent.SchemaDigest)
	var locked bool
	if ddl == "" || tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(16498714,1)`).Scan(&locked) != nil || !locked {
		return false, errBootstrapPassive
	}
	var count int
	var valid bool
	if tx.QueryRowContext(ctx, `SELECT count(*),
        coalesce(bool_and(nspowner=current_user::regrole),true)
        AND NOT EXISTS (SELECT FROM pg_prepared_xacts WHERE database=current_database())
        AND NOT EXISTS (SELECT FROM pg_namespace WHERE nspname NOT IN ('public','engine','assemblies','information_schema')
            AND nspname !~ '^pg_')
        AND NOT EXISTS (SELECT FROM pg_class WHERE relnamespace='public'::regnamespace)
        AND NOT EXISTS (SELECT FROM pg_proc WHERE pronamespace IN (SELECT oid FROM pg_namespace WHERE nspname IN ('engine','assemblies','public')))
        AND NOT EXISTS (SELECT FROM pg_type WHERE typnamespace='public'::regnamespace)
        AND EXISTS (SELECT FROM pg_stat_ssl WHERE pid=pg_backend_pid() AND ssl)
        AND (count(*)=2 OR NOT EXISTS (SELECT FROM pg_stat_activity WHERE datname=current_database() AND usename=current_user
                        AND pid<>pg_backend_pid() AND backend_type='client backend'))
        FROM pg_namespace WHERE nspname IN ('engine','assemblies')`).Scan(&count, &valid) != nil || !valid || count == 1 {
		return false, errBootstrapPassive
	}
	binding := q.migrationDigest()
	if count == 0 {
		if q.Action == initialSQLInspect {
			r.Schema, r.Member = observationAbsent, observationAbsent
			return false, nil
		}
		if q.Action != initialSQLSchema || !q.valid(time.Now()) {
			return false, errBootstrapPassive
		}
		if _, err = tx.ExecContext(ctx, `SET LOCAL search_path=engine,assemblies; SET LOCAL TIME ZONE 'UTC'; `+ddl); err != nil {
			return false, errBootstrapPassive
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO engine.cluster_schema_phases(release_sha,phase,completed_at)
              VALUES($1,'expand',floor(extract(epoch from transaction_timestamp()))::int)`, q.Intent.Seed.SourceSHA); err != nil {
			return false, errBootstrapPassive
		}
		// Only an internally computed sha256:hex value is interpolated here.
		// PostgreSQL's COMMENT utility does not support protocol parameters.
		if _, err = tx.ExecContext(ctx, "COMMENT ON SCHEMA engine IS 'borealis-initial:"+binding+"'"); err != nil {
			return false, errBootstrapPassive
		}
		created = true
	}
	// Tenure reads already hold SHARE on the same membership tables.
	// Do not upgrade to a writer lock in the middle of a passive read.
	if _, err = tx.ExecContext(ctx, "SET LOCAL search_path=pg_catalog"); err != nil || (!q.tenureRead() && lockInitialSeed(ctx, tx) != nil) {
		return false, errBootstrapPassive
	}
	var actual string
	if tx.QueryRowContext(ctx, readback).Scan(&actual) != nil || actual != expected {
		return false, errBootstrapPassive
	}
	if tx.QueryRowContext(ctx, `SELECT obj_description('engine'::regnamespace,'pg_namespace')=$1
        AND (SELECT count(*)=1 AND bool_and(release_sha=$2 AND phase='expand' AND completed_at>0) FROM engine.cluster_schema_phases)
        AND NOT EXISTS (SELECT FROM engine.patch_policies p CROSS JOIN engine.cluster_schema_phases s
            WHERE p.created_at IS DISTINCT FROM s.completed_at OR p.updated_at IS DISTINCT FROM s.completed_at
               OR p.install_start_ts IS NULL OR p.reboot_start_ts IS NULL
               OR p.install_start_ts % 604800 <> CASE p.role_scope WHEN 'Workstation' THEN 5*86400+7200 ELSE 6*86400+7200 END
               OR p.reboot_start_ts % 604800 <> 2*86400+3600
               OR p.install_start_ts NOT BETWEEN s.completed_at+1 AND s.completed_at+604800
               OR p.reboot_start_ts NOT BETWEEN s.completed_at+1 AND s.completed_at+604800)
        AND NOT EXISTS (SELECT FROM engine.patch_policy_rules r CROSS JOIN engine.cluster_schema_phases s WHERE r.created_at IS DISTINCT FROM s.completed_at)
        AND NOT EXISTS (SELECT FROM engine.cluster_state WHERE config_json::jsonb->>'initial_seed' IS DISTINCT FROM $3)`,
		"borealis-initial:"+binding, q.Intent.Seed.SourceSHA, q.seedDigest()).Scan(&valid) != nil || !valid {
		return false, errBootstrapPassive
	}
	r.Member, err = observeInitialMember(ctx, tx, q.Intent.Seed, q.Member, q.Intent.Release)
	if err != nil || q.Action == initialSQLSchema && r.Member != observationAbsent {
		return false, errBootstrapPassive
	}
	r.Schema, r.Migration = observationPresent, binding
	return created, nil
}
