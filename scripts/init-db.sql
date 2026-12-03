-- Local development bootstrap of the tender database (LLD §3.2, §12.13).
--
-- Runs once, as the compose superuser (POSTGRES_USER=postgres), when the
-- postgres volume is first created. The superuser is the local migration
-- role. It creates the service's login roles with local development
-- passwords; the migrations create the same roles when absent (without
-- passwords) and grant their privileges:
--
--   tender_app     API request handlers                 NOBYPASSRLS
--   tender_loop    worker loops and inbox, loop jobs    NOBYPASSRLS
--   tender_system  worker gauges, destruction job       BYPASSRLS
--   tender_purge   purge, erasure and departure jobs    BYPASSRLS
--   tender_relay   outbox relay (role unnamed in the LLD; local name)  BYPASSRLS
--
-- No role is a superuser: a superuser bypasses row-level security, so a pool
-- connected as one would never exercise the tenant policies, and the service
-- refuses to start when a pool's role is not the one it expects (§17.2 rule 3).
-- The passwords match scripts/pgbouncer/userlist.txt and scripts/dev-secrets.sh.

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tender_app') THEN
    CREATE ROLE tender_app LOGIN PASSWORD 'devpassword' NOSUPERUSER NOBYPASSRLS;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tender_loop') THEN
    CREATE ROLE tender_loop LOGIN PASSWORD 'devpassword' NOSUPERUSER NOBYPASSRLS;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tender_system') THEN
    CREATE ROLE tender_system LOGIN PASSWORD 'devpassword' NOSUPERUSER BYPASSRLS;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tender_purge') THEN
    CREATE ROLE tender_purge LOGIN PASSWORD 'devpassword' NOSUPERUSER BYPASSRLS;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tender_relay') THEN
    CREATE ROLE tender_relay LOGIN PASSWORD 'devpassword' NOSUPERUSER BYPASSRLS;
  END IF;
END
$$;

-- Extensions the migrations use (btree_gin for tender_shared_departments_idx,
-- deployment notes "Database"). The migrations declare them again with
-- CREATE EXTENSION IF NOT EXISTS.
CREATE EXTENSION IF NOT EXISTS btree_gin;
CREATE EXTENSION IF NOT EXISTS pgcrypto;

GRANT CONNECT ON DATABASE tender TO tender_app, tender_loop, tender_system, tender_purge, tender_relay;
GRANT USAGE ON SCHEMA public TO tender_app, tender_loop, tender_system, tender_purge, tender_relay;
