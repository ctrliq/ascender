-- Staged workload identity keys (internal/api/workload_identity.go): a key
-- can be published in jwks.json before it signs anything, so a relying
-- party that was given the keys rather than the discovery URL (Google
-- Cloud's --jwk-json-path, Vault's jwt_validation_pubkeys) can be updated
-- before the switch. A key listed here is staged; activating it removes it
-- from the list, and deleting the key removes it too.
--
-- No key can be made while one is staged, so an activated key is always
-- the newest, and the signing key stays the newest key that is not staged.
-- Before this runs, no key is staged: the keys behave as they always have.
CREATE TABLE IF NOT EXISTS ascender_workload_identity_staged_key (
    kid character varying(64) PRIMARY KEY REFERENCES main_workloadidentitykey (kid) ON DELETE CASCADE,
    staged timestamp with time zone NOT NULL
);
