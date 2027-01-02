CREATE TABLE IF NOT EXISTS engine.cluster_onboarding_targets (
    id TEXT PRIMARY KEY,
    operation_id TEXT NOT NULL REFERENCES engine.cluster_operations(id) ON DELETE CASCADE,
    cluster_id TEXT NOT NULL,
    ordinal BIGINT NOT NULL CHECK (ordinal BETWEEN 1 AND 2),
    management_ip TEXT NOT NULL,
    ssh_port BIGINT NOT NULL CHECK (ssh_port BETWEEN 1 AND 65535),
    host_key_algorithm TEXT NOT NULL,
    host_key_fingerprint TEXT NOT NULL,
    host_key_base64 TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','running','prepared','joined','recovery_required','completed','failed','cancelled')),
    credential_state TEXT NOT NULL DEFAULT 'available' CHECK (credential_state IN ('available','required')),
    current_step TEXT NOT NULL DEFAULT 'inspect',
    inspection_json TEXT NOT NULL DEFAULT '{}',
    inspected_at BIGINT NOT NULL DEFAULT 0,
    inspected_attempt BIGINT NOT NULL DEFAULT 0,
    inspected_generation BIGINT NOT NULL DEFAULT 0,
    operation_attempt BIGINT NOT NULL DEFAULT 1,
    lease_holder TEXT NOT NULL DEFAULT '',
    lease_generation BIGINT NOT NULL DEFAULT 0,
    lease_expires_at BIGINT NOT NULL DEFAULT 0,
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    UNIQUE(operation_id, ordinal),
    UNIQUE(operation_id, management_ip),
    UNIQUE(operation_id, host_key_fingerprint)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_cluster_onboarding_active_address
    ON engine.cluster_onboarding_targets(management_ip)
    WHERE state NOT IN ('completed','failed','cancelled');
CREATE TABLE IF NOT EXISTS engine.cluster_onboarding_credentials (
    target_id TEXT PRIMARY KEY REFERENCES engine.cluster_onboarding_targets(id) ON DELETE CASCADE,
    aegis_state_id BIGINT NOT NULL DEFAULT 1 CHECK (aegis_state_id=1)
    REFERENCES engine.aegis_cipher_state(id) ON DELETE CASCADE,
    aegis_generation TEXT NOT NULL,
    ciphertext TEXT NOT NULL CHECK (ciphertext LIKE 'aegis:v1:%' AND octet_length(ciphertext)<=262144),
    expires_at BIGINT NOT NULL,
    created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_cluster_onboarding_credentials_expiry
    ON engine.cluster_onboarding_credentials(expires_at);
