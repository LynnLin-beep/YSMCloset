// Package catalog 实现目录用例：元数据编辑、审核与批量打标。
//
// 约定（设计稿 §4.2、计划 T6/T7）：
//   - 只依赖 app.Tx，事务由调用方（internal/app）传入；本包不打开事务、不接触 SQL。
//   - 所有方法自行完成授权判定；不可见与不存在统一 domain.ErrNotFound（404），
//     角色不足 domain.ErrForbidden（403），版本冲突 domain.ErrPreconditionFailed（412）。
//   - 可见性判定由 policy 经 ModelVisibility 端口注入（本包不复制授权规则，
//     也不 import internal/policy，避免 shard 间编译依赖）。
package catalog

import (
	"context"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

const (
	// MaxDisplayNameRunes 是显示名长度上限（名称本身保留原文，只裁首尾空白）。
	MaxDisplayNameRunes = 200
	// MaxBulkItems 是批量打标单批对象数上限（全局约束默认 100）。
	MaxBulkItems = 100
)

// ModelVisibility 判定主体能否读取某个模型。
//
// 生产组装应注入 policy.Evaluator 的适配器；未注入时使用 DefaultVisibility。
type ModelVisibility interface {
	Visible(ctx context.Context, tx app.Tx, p domain.Principal, m *domain.Model) (bool, error)
}

// Deps 是 catalog 用例的外部协作者。零值可用：Clock 缺省为系统时钟，
// Visibility 缺省为 DefaultVisibility（不可判定时一律不可见，不 fail-open）。
type Deps struct {
	Clock      app.Clock
	Visibility ModelVisibility
}

// Service 是目录用例实现，无可变状态，可并发复用。
type Service struct {
	clock      app.Clock
	visibility ModelVisibility
}

// New 构造目录用例。
func New(deps Deps) *Service {
	s := &Service{clock: deps.Clock, visibility: deps.Visibility}
	if s.clock == nil {
		s.clock = systemClock{}
	}
	if s.visibility == nil {
		s.visibility = DefaultVisibility{}
	}
	return s
}

// systemClock 只在未注入时钟时兜底；用例逻辑一律经 Service.now 取时间。
type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// now 返回 UTC 微秒精度时间（domain.Time），与库内时间戳精度一致。
func (s *Service) now() time.Time { return domain.Time(s.clock.Now()) }

// visible 判定可读性。判定失败按错误上抛，绝不退化为「可见」。
func (s *Service) visible(ctx context.Context, tx app.Tx, p domain.Principal, m *domain.Model) error {
	ok, err := s.visibility.Visible(ctx, tx, p, m)
	if err != nil {
		return err
	}
	if !ok {
		// 不可见与不存在对外不可区分。
		return domain.ErrNotFound
	}
	return nil
}

// bumpCatalog 递增目录代次，使既有游标失效（仓储未提供 SettingsRepo 时跳过）。
func bumpCatalog(ctx context.Context, tx app.Tx, now time.Time) error {
	settings := tx.Settings()
	if settings == nil {
		return nil
	}
	return settings.BumpCatalog(ctx, now)
}
