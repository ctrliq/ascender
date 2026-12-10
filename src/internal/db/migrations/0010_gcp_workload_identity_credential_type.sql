-- The Google Cloud Workload Identity Federation credential type
-- (gcp_workload_identity), which gives a job a token Ascender signs for it
-- and the external_account configuration that trades it with Google's STS.
-- It is a managed type like the ones the baseline carries: the row names
-- it, with empty inputs and injectors, and
-- internal/models/managed_credential_types.json holds its fields; its
-- injector is built in (internal/tasks/credentials.go).
--
-- A custom credential type already called Google Cloud Workload Identity
-- Federation, of kind cloud, holds the (name, kind) the row needs. It
-- cannot simply be deleted (its credentials would go with it), so it is
-- renamed "Google Cloud Workload Identity Federation (custom <id>)" and
-- keeps its fields, injectors and credentials. Should another cloud type
-- already have that name, it becomes "... (custom <id>, 2)", or the first
-- number after that which is free.
UPDATE main_credentialtype t SET name = (
    SELECT c.name FROM (
        SELECT n, 'Google Cloud Workload Identity Federation (custom ' || t.id || CASE WHEN n = 1 THEN '' ELSE ', ' || n END || ')' AS name
        FROM generate_series(1, 1000) n
    ) c
    WHERE NOT EXISTS (SELECT 1 FROM main_credentialtype o WHERE o.kind = t.kind AND o.name = c.name)
    ORDER BY c.n LIMIT 1
), modified = now()
WHERE t.name = 'Google Cloud Workload Identity Federation' AND t.kind = 'cloud' AND t.namespace IS DISTINCT FROM 'gcp_workload_identity';
INSERT INTO main_credentialtype (created, modified, description, name, kind, managed, inputs, injectors, created_by_id, modified_by_id, namespace)
SELECT now(), now(), '', 'Google Cloud Workload Identity Federation', 'cloud', true, '{}', '{}', NULL, NULL, 'gcp_workload_identity'
WHERE NOT EXISTS (SELECT 1 FROM main_credentialtype WHERE namespace = 'gcp_workload_identity');
