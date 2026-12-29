package app

// 文件名 ↔ 自定义标签同步的用例层（ADR 0002）。
//
// 权限：只有管理员能触发整根同步或开启该功能（会重命名用户文件）。
// 自动改名（标签变更后）沿用触发它的那次请求的权限：调用方已经在编辑该模型。

import (
	"context"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// SetRootFilenameTags 开启/关闭某根的文件名同步（管理员，写审计）。
func (a *App) SetRootFilenameTags(ctx context.Context, p domain.Principal, rootID domain.RootID, enabled bool) error {
	if !p.IsAdmin() {
		return domain.ErrForbidden
	}
	return a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		root, err := tx.Roots().Get(ctx, rootID)
		if err != nil {
			return domain.ErrNotFound
		}
		if root.FilenameTags == enabled {
			return nil
		}
		if err := tx.Roots().SetFilenameTags(ctx, rootID, enabled); err != nil {
			return err
		}
		detail := "filename_tags=false"
		if enabled {
			detail = "filename_tags=true"
		}
		return a.audit(ctx, tx, p, "root.filename_tags", "root", string(rootID), detail)
	})
}

// SyncFilenames 对某根执行一次文件名 ↔ 标签同步（管理员）。
//
// apply=false 时是预演：只报告，不改文件也不改库。
func (a *App) SyncFilenames(ctx context.Context, p domain.Principal, rootID domain.RootID, apply bool) (*domain.FilenameSyncReport, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	if a.filenameSync == nil {
		return nil, domain.ErrUnsupported
	}
	// 先确认根存在且可见性上没问题（管理员本来就全可见，这里只为给出 404 而不是 500）。
	if err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Roots().Get(ctx, rootID); err != nil {
			return domain.ErrNotFound
		}
		return nil
	}); err != nil {
		return nil, err
	}
	report, err := a.filenameSync.SyncRoot(ctx, rootID, apply)
	if err != nil {
		return nil, err
	}
	if apply {
		// 汇总写一条审计：逐条改名已经在 scanner 里写过 source.rename，
		// 这里再记一次"谁触发了整根同步"。
		detail := "scanned=" + itoa(report.Scanned) + " tagged=" + itoa(report.Tagged) + " renamed=" + itoa(report.Renamed)
		actErr := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
			return a.audit(ctx, tx, p, "root.filename_sync", "root", string(rootID), detail)
		})
		if actErr != nil {
			a.log.ErrorContext(ctx, "audit filename sync failed", "err", actErr, "root", rootID)
		}
	}
	return &report, nil
}

// syncModelFilenameTimeout 是标签变更后那次改名的独立超时。
//
// 为什么给足 5 s：它包含一次数据库事务 + 一次 rename(2)，正常情况下是毫秒级；给足余量是
// 为了"慢磁盘上也不要半途放弃"——放弃会留下"库里标签已改、文件没改"的偏斜。
const syncModelFilenameTimeout = 5 * time.Second

// syncModelFilename 在标签变更后尝试同步该模型的文件名。
//
// 失败**不影响**已经提交的标签变更：改名是派生动作，失败会写 warning 日志并可由
// 整根同步（apply）修回来。返回的 entry 供调用方记录/调试。
//
// 关键：用 `context.WithoutCancel` 脱离请求上下文。标签变更已经在事务里提交了，此刻
// 客户端断开（ctx 取消）不该让"改名"这一步半途放弃——那会留下"库里标签已改、文件名没改"
// 的偏斜，而用户看到的是一致的界面，只有下次同步才会莫名其妙地修回来。
// 派生动作必须有**自己的**期限，而不是继承一个可能瞬间消失的请求。
func (a *App) syncModelFilename(ctx context.Context, modelID domain.ModelID) {
	if a.filenameSync == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncModelFilenameTimeout)
	defer cancel()
	entry, err := a.filenameSync.SyncModel(ctx, modelID)
	if err != nil {
		a.log.WarnContext(ctx, "filename sync after tag change failed", "err", err, "model", modelID)
		return
	}
	switch entry.Reason {
	case domain.FilenameSyncRenamed, domain.FilenameSyncTagged:
		a.log.InfoContext(ctx, "filename sync after tag change",
			"model", modelID, "reason", entry.Reason, "old", entry.OldRelPath, "new", entry.NewRelPath)
	case domain.FilenameSyncTargetExists, domain.FilenameSyncWriteDenied,
		domain.FilenameSyncRenameFailed, domain.FilenameSyncPersistFailed:
		a.log.WarnContext(ctx, "filename sync skipped after tag change",
			"model", modelID, "reason", entry.Reason, "detail", entry.Detail)
	}
}

// itoa 是本地整数格式化（避免为一个用例引入 strconv 依赖到文件顶部）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
