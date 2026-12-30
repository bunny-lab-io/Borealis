-- Compare only the Borealis-owned on-disk structure and immutable fresh seeds.
-- Exclude OIDs, the server's locale, generated constraint names and version-
-- specific NOT NULL constraints (column nullability is verified explicitly).
WITH relations AS (
  SELECT c.oid, n.nspname || '.' || c.relname AS id, c.relkind, c.relowner=current_user::regrole AS owned,
         c.relpersistence, c.relrowsecurity, c.relforcerowsecurity, c.relhasrules
    FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
   WHERE n.nspname IN ('engine','assemblies')
), parts AS (
  SELECT jsonb_build_array('object',id,relkind,owned,relpersistence,relrowsecurity,relforcerowsecurity,relhasrules) AS entry
    FROM relations
  UNION ALL
  SELECT jsonb_build_array('column',r.id,a.attnum,a.attname,format_type(a.atttypid,a.atttypmod),
    a.attnotnull,a.attidentity,a.attgenerated,pg_get_expr(d.adbin,d.adrelid))
    FROM relations r JOIN pg_attribute a ON a.attrelid=r.oid
    LEFT JOIN pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum
   WHERE a.attnum>0 AND NOT a.attisdropped AND r.relkind='r'
  UNION ALL
  SELECT jsonb_build_array('index',r.id,i.indisvalid,i.indisready,pg_get_indexdef(i.indexrelid))
    FROM relations r JOIN pg_index i ON i.indexrelid=r.oid
  UNION ALL
  SELECT jsonb_build_array('constraint',r.id,t.convalidated,pg_get_constraintdef(t.oid))
    FROM relations r JOIN pg_constraint t ON t.conrelid=r.oid WHERE t.contype<>'n'
  UNION ALL
  SELECT jsonb_build_array('trigger',r.id,t.tgname) FROM relations r JOIN pg_trigger t ON t.tgrelid=r.oid WHERE NOT t.tgisinternal
  UNION ALL
  SELECT jsonb_build_array('policy',to_jsonb(p)-ARRAY['install_start_ts','reboot_start_ts','created_at','updated_at'])
    FROM engine.patch_policies p
  UNION ALL
  SELECT jsonb_build_array('rule',to_jsonb(r)-'created_at') FROM engine.patch_policy_rules r
)
SELECT 'sha256:' || encode(sha256(convert_to(string_agg(entry::text,E'\n' ORDER BY entry::text COLLATE "C"),'UTF8')),'hex')
  FROM parts
