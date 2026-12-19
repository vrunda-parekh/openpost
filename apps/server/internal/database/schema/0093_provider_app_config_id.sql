-- Facebook Login for Business configuration selected for this provider app.
-- The ID is public configuration metadata, not a credential.
ALTER TABLE provider_apps
    ADD COLUMN config_id text NOT NULL DEFAULT '';
