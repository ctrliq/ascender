-- The 1Password Connect Server Lookup credential type, for the
-- onepassword_connect credential plugin
-- (src/internal/credplugins/onepassword.go). It is a managed type like the
-- ones the baseline carries: the row names it, with empty inputs and
-- injectors, and internal/models/managed_credential_types.json holds its
-- fields and metadata.
--
-- Its kind is external, which a custom credential type can never be, so no
-- existing row can hold its (name, kind).
INSERT INTO main_credentialtype (created, modified, description, name, kind, managed, inputs, injectors, created_by_id, modified_by_id, namespace)
SELECT now(), now(), '', '1Password Connect Server Lookup', 'external', true, '{}', '{}', NULL, NULL, 'onepassword_connect'
WHERE NOT EXISTS (SELECT 1 FROM main_credentialtype WHERE namespace = 'onepassword_connect');
