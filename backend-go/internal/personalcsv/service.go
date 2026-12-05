package personalcsv

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"player-stats-backend-go/internal/importer"
	"player-stats-backend-go/internal/storage"
)

const formatDate = "2006-01-02"

var (
	ErrUnauthorized = errors.New("请先私聊机器人验证此服务器的游戏账号归属")
	ErrRange        = errors.New("日期须为 YYYY-MM-DD，最多查询 90 天，且不能查询未来")
	ErrServer       = errors.New("请指定主服或生电服")
	ErrProof        = errors.New("验证码未确认或已过期，请在对应游戏服输入命令后重试")
	ErrBusy         = errors.New("任务正在处理，请稍后重试")
	ErrUnavailable  = errors.New("明细服务暂时不可用")
	ErrMissing      = errors.New("导出任务不存在或已到期")
	codePattern     = regexp.MustCompile("^[a-f0-9]{32}$")
)

type Subject struct{ Actor, Player string }

type Range struct {
	Server string `json:"serverId" jsonschema:"main 为主服，sub 为生电服"`
	From   string `json:"fromDate,omitempty"`
	To     string `json:"toDate,omitempty"`
	Days   int    `json:"days,omitempty" jsonschema:"未指定日期时默认最近30天，范围1至90"`
}

type Challenge struct {
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type Service struct {
	db     *storage.DB
	source eventSource
	loc    *time.Location
	jobs   *exports
}

type eventSource interface {
	CheckOwnershipProof(context.Context, string, string, string) (bool, error)
	VisitPersonalEvents(context.Context, string, string, time.Time, time.Time, func(importer.LogQueryRow) error) (importer.EventCoverage, error)
}

func New(db *storage.DB, source eventSource, loc *time.Location, root string) (*Service, error) {
	jobs, err := newExports(root)
	if err != nil {
		return nil, err
	}
	return &Service{db: db, source: source, loc: loc, jobs: jobs}, nil
}

func (s *Service) Close() { s.jobs.close() }

func validServer(server string) bool { return server == "main" || server == "sub" }

func (s *Service) bounds(input Range) (time.Time, time.Time, error) {
	if !validServer(input.Server) {
		return time.Time{}, time.Time{}, ErrServer
	}
	now := time.Now().In(s.loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.loc)
	to := today
	var err error
	if input.To != "" {
		to, err = time.ParseInLocation(formatDate, input.To, s.loc)
		if err != nil || to.After(today) {
			return time.Time{}, time.Time{}, ErrRange
		}
	}
	if input.Days < 0 || input.Days > 90 || (input.Days != 0 && input.From != "") {
		return time.Time{}, time.Time{}, ErrRange
	}
	days := input.Days
	if days == 0 {
		days = 30
	}
	from := to.AddDate(0, 0, 1-days)
	if input.From != "" {
		from, err = time.ParseInLocation(formatDate, input.From, s.loc)
		if err != nil || from.After(to) || to.After(from.AddDate(0, 0, 89)) {
			return time.Time{}, time.Time{}, ErrRange
		}
	}
	return from, to, nil
}

func checkSubject(subject Subject) error {
	if subject.Actor == "" || subject.Player == "" {
		return ErrUnauthorized
	}
	return nil
}

func (s *Service) Begin(ctx context.Context, subject Subject, server string) (Challenge, error) {
	if !validServer(server) {
		return Challenge{}, ErrServer
	}
	if err := checkSubject(subject); err != nil {
		return Challenge{}, err
	}
	now := time.Now()
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return Challenge{}, err
	}
	code := fmt.Sprintf("%08x%x", now.Unix(), random)
	expires := now.Add(15 * time.Minute)
	err := s.db.Write(ctx, func(tx *storage.Tx) error {
		if _, err := tx.ExecContext(ctx, "delete from player_ownership_challenges where expires_at <= ?", now.Unix()); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `
            insert into player_ownership_challenges(actor,server_id,player_key,code_hash,expires_at) values(?,?,?,?,?)
            on conflict(actor,server_id) do update set player_key=excluded.player_key,
              code_hash=excluded.code_hash,expires_at=excluded.expires_at
            where player_ownership_challenges.expires_at <= ?`,
			subject.Actor, server, storage.Fold(subject.Player), codeHash(code), expires.Unix(), expires.Add(-15*time.Second).Unix())
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err == nil && n == 0 {
			return ErrBusy
		}
		return err
	})
	if err != nil {
		return Challenge{}, err
	}
	return Challenge{Code: code, ExpiresAt: expires}, nil
}

func (s *Service) Confirm(ctx context.Context, subject Subject, server, code string) error {
	if !validServer(server) {
		return ErrServer
	}
	if err := checkSubject(subject); err != nil {
		return err
	}
	code = strings.TrimSpace(code)
	if !codePattern.MatchString(code) {
		return ErrProof
	}
	key, digest := storage.Fold(subject.Player), codeHash(code)
	var matched int
	err := s.db.QueryRowContext(ctx, `
        select 1 from player_ownership_challenges
        where actor=? and server_id=? and player_key=? and code_hash=? and expires_at>?`,
		subject.Actor, server, key, digest, time.Now().Unix()).Scan(&matched)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrProof
	}
	if err != nil {
		return err
	}
	found, err := s.source.CheckOwnershipProof(ctx, server, subject.Player, code)
	if err != nil {
		return errors.Join(ErrProof, err)
	}
	if !found {
		return ErrProof
	}
	return s.db.Write(ctx, func(tx *storage.Tx) error {
		now := time.Now().Unix()
		result, err := tx.ExecContext(ctx, `
            delete from player_ownership_challenges where actor=? and server_id=?
            and player_key=? and code_hash=? and expires_at>?`, subject.Actor, server, key, digest, now)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrProof
		}
		if _, err := tx.ExecContext(ctx, "delete from player_ownership where server_id=? and player_key=? and actor<>?",
			server, key, subject.Actor); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
            insert into player_ownership(actor,server_id,player_key,verified_at) values (?,?,?,?)
            on conflict(actor,server_id) do update set player_key=excluded.player_key, verified_at=excluded.verified_at`,
			subject.Actor, server, key, now)
		return err
	})
}

func (s *Service) require(ctx context.Context, subject Subject, server string) error {
	if err := checkSubject(subject); err != nil {
		return err
	}
	var ok int
	err := s.db.QueryRowContext(ctx,
		"select 1 from player_ownership where actor=? and server_id=? and player_key=?",
		subject.Actor, server, storage.Fold(subject.Player)).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnauthorized
	}
	return err
}

func codeHash(code string) string {
	hash := sha256.Sum256([]byte(code))
	return hex.EncodeToString(hash[:])
}
