CREATE TABLE IF NOT EXISTS engine.site_agent_install_links (
    id BIGSERIAL PRIMARY KEY,
    site_id BIGINT NOT NULL REFERENCES engine.sites(id) ON DELETE CASCADE,
    platform TEXT NOT NULL,
    artifact_id TEXT NOT NULL,
    link_nonce TEXT NOT NULL,
    issued_at BIGINT NOT NULL DEFAULT 0,
    expires_at BIGINT NOT NULL DEFAULT 0,
    revoked_at BIGINT NOT NULL DEFAULT 0,
    download_count BIGINT NOT NULL DEFAULT 0,
    last_downloaded_at BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_site_agent_install_links_site ON engine.site_agent_install_links(site_id, platform, artifact_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_site_agent_install_links_active ON engine.site_agent_install_links(site_id, platform) WHERE revoked_at = 0;
