-- Verification-only application role (non-owner) so privilege faults can be injected.
DO $$
BEGIN
   IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'auth_app') THEN
      CREATE ROLE auth_app LOGIN PASSWORD 'changeit';
   END IF;
END
$$;
