-- One database and its roles for each real IAM service of docker-compose.blackbox.yml. Each service
-- applies its own migrations.
CREATE ROLE catalog_admin_app LOGIN PASSWORD 'devpassword' SUPERUSER;
CREATE DATABASE catalog_admin OWNER catalog_admin_app;

-- Org & Membership enforces row-level security on its application role only.
CREATE ROLE org_membership_app LOGIN PASSWORD 'devpassword' NOSUPERUSER NOBYPASSRLS;
CREATE ROLE org_membership_migrator LOGIN PASSWORD 'devpassword' BYPASSRLS;
CREATE DATABASE org_membership OWNER org_membership_migrator;

\connect org_membership
CREATE EXTENSION IF NOT EXISTS citext;
CREATE EXTENSION IF NOT EXISTS pgcrypto;
GRANT USAGE ON SCHEMA public TO org_membership_app;
GRANT USAGE, CREATE ON SCHEMA public TO org_membership_migrator;
