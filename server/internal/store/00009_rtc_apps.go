package store

import (
	"context"

	"github.com/uptrace/bun"
)

func init() {
	Migrations.MustRegister(rtcAppsUp, func(context.Context, *bun.DB) error { return nil })
}

func rtcAppsUp(ctx context.Context, db *bun.DB) error {
	for _, model := range []any{(*RTCApp)(nil), (*RTCRoom)(nil)} {
		if _, err := db.NewCreateTable().Model(model).IfNotExists().Exec(ctx); err != nil {
			return err
		}
	}
	for _, idx := range []*bun.CreateIndexQuery{
		db.NewCreateIndex().Model((*RTCApp)(nil)).Index("idx_rtc_apps_user").Column("user_id"),
		db.NewCreateIndex().Model((*RTCRoom)(nil)).Index("idx_rtc_rooms_user").Column("user_id", "created_at"),
		db.NewCreateIndex().Model((*RTCRoom)(nil)).Index("idx_rtc_rooms_state").Column("state", "expires_at"),
	} {
		if _, err := idx.IfNotExists().Exec(ctx); err != nil && !isDuplicateErr(err) {
			return err
		}
	}
	return nil
}
