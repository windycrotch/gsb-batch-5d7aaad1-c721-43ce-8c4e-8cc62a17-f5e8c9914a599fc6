-- Session credential keys identify exactly one keystore row. The renewal
-- protocol rotates p_key/s_key in place atomically; these unique indexes are
-- a database-level backstop against duplicate concurrent rotations.
CREATE UNIQUE INDEX IF NOT EXISTS keystore_p_key_unique_idx
    ON keystore (p_key);

CREATE UNIQUE INDEX IF NOT EXISTS keystore_s_key_unique_idx
    ON keystore (s_key);
