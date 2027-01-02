"""Compile the canonical fresh PostgreSQL fixture for the fixed C2 initializer.

Only the test lane records statements. No live initializer accepts a script,
a path, a database choice, or SQL parameters from the installation request.
"""

from __future__ import annotations

from pathlib import Path
from unittest.mock import patch

from psycopg.sql import Literal
from sqlalchemy import event

from Data.Engine import database
from Data.Engine.db import dbapi, get_database_manager


ROOT = Path(__file__).resolve().parents[3]
BOOT = ROOT / "Data/Engine/Containers/api-backend/internal/clusterbootstrap"
TARGET = BOOT / "initial_schema.sql"
API = BOOT.parents[1] / "cmd/api-backend"


def build(database_url: str, progress: list[str]) -> str:
    # A fresh database is required. Legacy additive/repair branches and their
    # transaction boundaries are intentionally never compiled.
    manager = get_database_manager(database_url)
    with manager.engine.connect() as connection:
        if connection.exec_driver_sql(
            "SELECT FROM pg_namespace WHERE nspname IN ('engine','assemblies')"
        ).first() is not None:
            raise RuntimeError("Fresh schema compilation needs an unused integration database")
    ddl: list[str] = []
    execute = dbapi.Cursor.execute
    # Preserve the real fixture's seed values. Only in the compiled plan turn
    # dynamic policy times into equivalent UTC transaction-relative values.
    pending: dict[int, str] = {}
    schedule = database._patch_policy_default_start_ts

    def track_schedule(day, hour):
        actual = schedule(day, hour)
        offset = day * 24 + hour
        pending[actual] = (
            f"extract(epoch from date_trunc('week', transaction_timestamp() - interval '{offset} hours') "
            f"+ interval '{offset + 168} hours')::int"
        )
        return actual

    def record(cursor, statement, params=None):
        result = execute(cursor, statement, params)
        sql, values, _ = dbapi._translate_sql(statement, params)
        if not sql or sql.lstrip().upper().startswith("SELECT"):
            return result
        # No legacy repair or deletion against customer data. The only
        # populated rows on fresh initialization are the patch policy seeds.
        if sql == "DROP INDEX IF EXISTS uq_user_passkeys_credential_id":
            return result
        if sql.upper().startswith(("UPDATE ", "DELETE ")):
            if cursor.rowcount and not sql.lstrip().upper().startswith("UPDATE PATCH_POLICIES"):
                raise RuntimeError("Unexpected fresh data repair")
            return result
        if not sql.upper().startswith(("CREATE ", "ALTER TABLE ", "INSERT INTO ")):
            raise RuntimeError(f"Unexpected fresh statement {sql[:40]}")
        if values:
            if not sql.upper().startswith("INSERT INTO PATCH_POLIC"):
                raise RuntimeError("Unexpected parameterized fresh statement")
            parts = sql.split("%s")
            args = []
            for index, value in enumerate(values):
                if index >= len(values) - (2 if sql.startswith("INSERT INTO patch_policies(") else 1):
                    args.append("floor(extract(epoch from transaction_timestamp()))::int")
                elif isinstance(value, int) and value in pending:
                    args.append(pending[value])
                else:
                    args.append(Literal(value).as_string())
            sql = parts[0] + "".join(arg + tail for arg, tail in zip(args, parts[1:], strict=True))
        ddl.append(" ".join(line.strip() for line in sql.splitlines()))
        return result

    def schema(_connection, _cursor, statement, *_args):
        # DatabaseManager.ensure_schemas() runs before each new connection.
        if statement.startswith("CREATE SCHEMA IF NOT EXISTS "):
            fresh = statement.replace(" IF NOT EXISTS ", " ", 1)
            if fresh not in ddl:
                ddl.append(fresh)

    event.listen(manager.engine, "after_cursor_execute", schema)
    try:
        with patch.object(dbapi.Cursor, "execute", record), patch.object(
            database, "_patch_policy_default_start_ts", track_schedule
        ):
            database.initialise_engine_database(database_url, progress_callback=progress.append)
    finally:
        event.remove(manager.engine, "after_cursor_execute", schema)
    with manager.engine.connect() as connection:
        # The ordinary Go API owns these definitions outside the Python
        # initializer. Protected processes verify only, so include the same
        # CREATE statements in the fixed plan and its independent catalog.
        for source in ("cluster_onboarding.sql", "site_agent_install_links.sql"):
            for sql in (API / source).read_text().removesuffix(";\n").split(";\n"):
                if ";" in sql or not sql.startswith(("CREATE TABLE ", "CREATE INDEX ", "CREATE UNIQUE INDEX ")):
                    raise RuntimeError(f"Unexpected fresh API statement in {source}")
                connection.exec_driver_sql(sql, execution_options={"no_parameters": True})
                ddl.append(" ".join(line.strip() for line in sql.splitlines()))
        connection.exec_driver_sql("SET LOCAL search_path=pg_catalog")
        state = connection.exec_driver_sql((BOOT / "initial_catalog.sql").read_text()).scalar_one()
    return (
        "-- Code generated by Tests/integration/database/compile_initial_schema.py. DO NOT EDIT.\n"
        f"-- catalog {state}\n"
        + ";\n".join(ddl) + ";\n"
    )
