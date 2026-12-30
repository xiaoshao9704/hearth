package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/uptrace/bun"
)

type RTCApp struct {
	bun.BaseModel   `bun:"table:rtc_apps"`
	ID              string   `bun:",pk,type:varchar(32)" json:"id"`
	UserID          int64    `bun:",notnull" json:"-"`
	Digest          string   `bun:",unique,notnull,type:varchar(64)" json:"-"`
	Name            string   `bun:",notnull,type:varchar(64)" json:"name"`
	Namespace       string   `bun:",notnull,type:varchar(32)" json:"namespace"`
	MaxParticipants int      `bun:",notnull" json:"max_participants"`
	Sources         []string `bun:",type:text,notnull" json:"sources"`
	ExpiresAt       int64    `bun:",notnull" json:"expires_at"`
	CreatedAt       int64    `bun:",notnull" json:"created_at"`
}

func (s *Store) RTCApps(ctx context.Context, uid int64) ([]RTCApp, error) {
	apps := []RTCApp{}
	err := s.bun.NewSelect().Model(&apps).Where("user_id = ?", uid).Order("created_at DESC").Scan(ctx)
	return apps, err
}

func (s *Store) InsertRTCApp(ctx context.Context, app *RTCApp) error {
	_, err := s.bun.NewInsert().Model(app).Exec(ctx)
	return err
}

func (s *Store) RTCAppByDigest(ctx context.Context, digest string) (*RTCApp, error) {
	app := new(RTCApp)
	err := s.bun.NewSelect().Model(app).Where("digest = ?", digest).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return app, err
}

func (s *Store) ChangeRTCApp(ctx context.Context, uid int64, id, digest string, now int64) error {
	var res sql.Result
	var err error
	if digest == "" {
		res, err = s.bun.NewRaw("DELETE FROM rtc_apps WHERE user_id = ? AND id = ?", uid, id).Exec(ctx)
	} else {
		res, err = s.bun.NewRaw("UPDATE rtc_apps SET digest = ? WHERE user_id = ? AND id = ? AND expires_at > ?", digest, uid, id, now).Exec(ctx)
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// 先登记再创建，先禁入再关房。中断后仍有实例与房间名可供回收；已关闭记录只用于幂等。
const (
	RTCOpening = "opening"
	RTCActive  = "active"
	RTCClosing = "closing"
	RTCClosed  = "closed"
)

type RTCRoom struct {
	bun.BaseModel   `bun:"table:rtc_rooms"`
	ID              string `bun:",pk,type:varchar(32)" json:"id"`
	UserID          int64  `bun:",notnull" json:"-"`
	AppID           string `bun:",notnull,type:varchar(32),unique:rtc_request" json:"-"`
	RequestID       string `bun:",notnull,type:varchar(36),unique:rtc_request" json:"-"`
	Room            string `bun:",notnull,type:varchar(80)" json:"room"`
	Alias           string `bun:",notnull,type:varchar(32)" json:"-"`
	InstanceID      string `bun:",notnull,type:varchar(128)" json:"-"`
	State           string `bun:",notnull,type:varchar(12)" json:"-"`
	MaxParticipants int    `bun:",notnull" json:"-"`
	TTLSeconds      int    `bun:",notnull" json:"-"`
	CreatedAt       int64  `bun:",notnull" json:"-"`
	ExpiresAt       int64  `bun:",notnull" json:"expires_at"`
}

func (s *Store) RTCRoom(ctx context.Context, app *RTCApp, id, requestID string) (*RTCRoom, error) {
	room := new(RTCRoom)
	q := s.bun.NewSelect().Model(room).Where("user_id = ? AND app_id = ?", app.UserID, app.ID)
	if requestID != "" {
		q = q.Where("request_id = ?", requestID)
	} else {
		q = q.Where("id = ?", id)
	}
	err := q.Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return room, err
}

func (s *Store) RTCRoomCounts(ctx context.Context, uid, since int64) (open, recent int, err error) {
	err = s.bun.NewRaw(`SELECT COUNT(CASE WHEN state <> ? THEN 1 END), COUNT(CASE WHEN created_at >= ? THEN 1 END)
 FROM rtc_rooms WHERE user_id = ?`, RTCClosed, since, uid).Scan(ctx, &open, &recent)
	return
}

func (s *Store) InsertRTCRoom(ctx context.Context, room *RTCRoom) error {
	_, err := s.bun.NewInsert().Model(room).Exec(ctx)
	return err
}

func (s *Store) SetRTCRoomState(ctx context.Context, room *RTCRoom, state string) error {
	res, err := s.bun.NewRaw("UPDATE rtc_rooms SET state = ?, instance_id = ? WHERE id = ? AND state = ?", state, room.InstanceID, room.ID, room.State).Exec(ctx)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	room.State = state
	return nil
}

// 用户或应用删除后保留房间行，直到原实例确认关闭。
func (s *Store) StaleRTCRooms(ctx context.Context, now int64, appID string) ([]RTCRoom, error) {
	var rooms []RTCRoom
	q := s.bun.NewSelect().Model(&rooms).ModelTableExpr("rtc_rooms AS r").ColumnExpr("r.*").
		Join("LEFT JOIN rtc_apps AS a ON a.id = r.app_id AND a.user_id = r.user_id").
		Join("LEFT JOIN users AS u ON u.id = r.user_id").
		Where("r.state <> ?", RTCClosed).
		Where("(r.state = ? OR (r.state = ? AND r.created_at < ?) OR r.expires_at <= ? OR a.id IS NULL OR a.expires_at <= ? OR u.id IS NULL OR u.disabled <> 0 OR u.role = ?)", RTCClosing, RTCOpening, now-30000, now, now, RoleGuest)
	if appID != "" {
		q = q.Where("r.app_id = ?", appID)
	}
	err := q.Scan(ctx)
	return rooms, err
}

func (s *Store) PurgeRTCRooms(ctx context.Context, before int64) error {
	_, err := s.bun.NewRaw("DELETE FROM rtc_rooms WHERE state = ? AND created_at < ?", RTCClosed, before).Exec(ctx)
	return err
}
