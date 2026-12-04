package repo

import (
	"fmt"

	"toktik/repo/model"

	"gorm.io/gorm"
)

// RelationUniqueIndex is the composite unique index enforcing that a given
// (user_id, target_id) pair has at most one relation row. The name matches the
// uniqueIndex tag on model.Relation so AutoMigrate and this helper converge.
const RelationUniqueIndex = "relation_user_target"

// EnsureRelationSchema makes the relations table safe for idempotent
// follow/unfollow:
//
//   - creates the table (with the model's indexes) when it does not exist;
//   - collapses legacy duplicate rows for the same user pair, keeping the best
//     row (an active, non-soft-deleted row first, then the smallest id);
//   - creates the composite unique index on (user_id, target_id) if missing.
//
// The relation service's Follow writes an INSERT ... ON CONFLICT against this
// index, so the database itself guarantees that repeated/concurrent follows
// can never leave duplicate relation records.
func EnsureRelationSchema(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("ensure relation schema: nil gorm db")
	}

	if !db.Migrator().HasTable(&model.Relation{}) {
		if err := db.AutoMigrate(&model.Relation{}); err != nil {
			return fmt.Errorf("auto migrate relations table: %w", err)
		}
	}

	// Collapse existing duplicates before creating the unique index, otherwise
	// CREATE UNIQUE INDEX would fail on dirty data. ROW_NUMBER picks one keeper
	// per (user_id, target_id): prefer an active row, then the earliest id.
	deduplicateSQL := `
WITH ranked AS (
    SELECT id,
           ROW_NUMBER() OVER (
               PARTITION BY user_id, target_id
               ORDER BY CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END, id
           ) AS rn
    FROM relations
)
DELETE FROM relations AS r
USING ranked
WHERE r.id = ranked.id
  AND ranked.rn > 1;`
	if err := db.Exec(deduplicateSQL).Error; err != nil {
		return fmt.Errorf("deduplicate relations: %w", err)
	}

	createIndexSQL := fmt.Sprintf(
		`CREATE UNIQUE INDEX IF NOT EXISTS %s ON relations (user_id, target_id);`,
		RelationUniqueIndex,
	)
	if err := db.Exec(createIndexSQL).Error; err != nil {
		return fmt.Errorf("create unique index %s on relations: %w", RelationUniqueIndex, err)
	}

	return nil
}
