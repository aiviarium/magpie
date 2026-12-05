-- The apps that declared themselves through magpie.apps: what each said it
-- is, and who said so. Their collections stay in app_schemas and their
-- settings in setting_decls.
CREATE TABLE magpie.apps (
    namespace text PRIMARY KEY,
    version text NOT NULL,
    declared_by text NOT NULL,
    declared_at timestamp with time zone DEFAULT now() NOT NULL
);
