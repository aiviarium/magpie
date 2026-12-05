-- How a person signs in at the identity provider, such as ada@example.com,
-- beside their name and email address from it.
ALTER TABLE rookery.users ADD COLUMN login text;
