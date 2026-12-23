-- The Infisical Secrets Lookup credential types, for the infisical and
-- infisical_oidc credential plugins (src/internal/credplugins/infisical.go):
-- the first logs a machine identity in with a client ID and secret, the
-- second logs in as the job, with a token Ascender signs for it. They are
-- managed types like the ones the baseline carries: each row names its
-- type, with empty inputs and injectors, and
-- internal/models/managed_credential_types.json holds its fields and
-- metadata.
--
-- Their kind is external, which a custom credential type can never be, so
-- no existing row can hold their (name, kind).
INSERT INTO main_credentialtype (created, modified, description, name, kind, managed, inputs, injectors, created_by_id, modified_by_id, namespace)
SELECT now(), now(), '', 'Infisical Secrets Lookup', 'external', true, '{}', '{}', NULL, NULL, 'infisical'
WHERE NOT EXISTS (SELECT 1 FROM main_credentialtype WHERE namespace = 'infisical');
INSERT INTO main_credentialtype (created, modified, description, name, kind, managed, inputs, injectors, created_by_id, modified_by_id, namespace)
SELECT now(), now(), '', 'Infisical Secrets Lookup (OIDC)', 'external', true, '{}', '{}', NULL, NULL, 'infisical_oidc'
WHERE NOT EXISTS (SELECT 1 FROM main_credentialtype WHERE namespace = 'infisical_oidc');
