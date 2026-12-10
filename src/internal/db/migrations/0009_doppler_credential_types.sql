-- The Doppler credential types (src/internal/credplugins/doppler.go): the
-- Doppler Secrets Lookup (doppler) and Doppler Short-Lived Service Token
-- Lookup (doppler_service_token) plugins, and the Doppler type
-- (doppler_token), which hands a token to the job. They are managed types
-- like the ones the baseline carries: the rows name them, with empty inputs
-- and injectors, and internal/models/managed_credential_types.json holds
-- their fields and metadata; Doppler's injector is built in
-- (internal/tasks/credentials.go).
--
-- The lookups' kind is external, which a custom credential type can never
-- be, so no existing row can hold their (name, kind).
INSERT INTO main_credentialtype (created, modified, description, name, kind, managed, inputs, injectors, created_by_id, modified_by_id, namespace)
SELECT now(), now(), '', 'Doppler Secrets Lookup', 'external', true, '{}', '{}', NULL, NULL, 'doppler'
WHERE NOT EXISTS (SELECT 1 FROM main_credentialtype WHERE namespace = 'doppler');
INSERT INTO main_credentialtype (created, modified, description, name, kind, managed, inputs, injectors, created_by_id, modified_by_id, namespace)
SELECT now(), now(), '', 'Doppler Short-Lived Service Token Lookup', 'external', true, '{}', '{}', NULL, NULL, 'doppler_service_token'
WHERE NOT EXISTS (SELECT 1 FROM main_credentialtype WHERE namespace = 'doppler_service_token');
-- A custom credential type already called Doppler, of kind cloud, holds the
-- (name, kind) the Doppler row needs. It cannot simply be deleted (its
-- credentials would go with it), so it is renamed "Doppler (custom <id>)"
-- and keeps its fields, injectors and credentials. Should another cloud type
-- already have that name, it becomes "Doppler (custom <id>, 2)", or the
-- first number after that which is free.
UPDATE main_credentialtype t SET name = (
    SELECT c.name FROM (
        SELECT n, 'Doppler (custom ' || t.id || CASE WHEN n = 1 THEN '' ELSE ', ' || n END || ')' AS name
        FROM generate_series(1, 1000) n
    ) c
    WHERE NOT EXISTS (SELECT 1 FROM main_credentialtype o WHERE o.kind = t.kind AND o.name = c.name)
    ORDER BY c.n LIMIT 1
), modified = now()
WHERE t.name = 'Doppler' AND t.kind = 'cloud' AND t.namespace IS DISTINCT FROM 'doppler_token';
INSERT INTO main_credentialtype (created, modified, description, name, kind, managed, inputs, injectors, created_by_id, modified_by_id, namespace)
SELECT now(), now(), '', 'Doppler', 'cloud', true, '{}', '{}', NULL, NULL, 'doppler_token'
WHERE NOT EXISTS (SELECT 1 FROM main_credentialtype WHERE namespace = 'doppler_token');
