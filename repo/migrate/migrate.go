package main

import (
	"fmt"
	"toktik/constant/config"
	"toktik/repo"
	"toktik/repo/model"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func main() {
	var err error
	db, err := gorm.Open(
		postgres.New(
			postgres.Config{
				DSN: config.EnvConfig.GetDSN(),
			}), &gorm.Config{
			DisableForeignKeyConstraintWhenMigrating: true,
		})
	if err != nil {
		panic(fmt.Errorf("db connection failed: %v", err))
	}
	if err = db.AutoMigrate(&model.UserToken{}, &model.User{}, &model.Video{}, &model.Comment{}, &model.Favorite{}); err != nil {
		panic(fmt.Errorf("db migrate failed: %v", err))
	}
	// The relations table needs de-duplication of legacy duplicate rows before
	// the composite unique index (user_id, target_id) can be created, and the
	// relation service relies on that index for idempotent follow upserts.
	if err = repo.EnsureRelationSchema(db); err != nil {
		panic(fmt.Errorf("relation schema ensure failed: %v", err))
	}
}
