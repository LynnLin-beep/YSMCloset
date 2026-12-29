package scanner

// 文件名 ↔ 自定义标签双向同步（ADR 0002）。
//
// 与对账共用**同一条按根互斥锁**：否则对账可能看到「旧路径消失 + 新路径出现」，
// 把它当成删除 + 新增，导致模型 ID 变化、标签与审核记录错位。
//
// 顺序固定为「先文件、后数据库」：数据库更新失败时把文件改回原名，
// 避免出现「文件改了但库没改」的悬空状态。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/filenametags"
	"github.com/LynnLin-beep/YSMCloset/internal/modelversion"
	"github.com/LynnLin-beep/YSMCloset/internal/textnorm"
)

// FileNameSyncPolicy 返回本包使用的同步策略。
//
// 只同步 custom 标签（ADR 0002 §2）：author/work/character/rating 有语义约束，
// 塞进文件名会把语义搅乱。
func FileNameSyncPolicy() filenametags.Policy { return filenametags.DefaultPolicy() }

// SyncFilenames 对某个根做一次文件名 ↔ 标签同步。
//
// apply=false 时是**预演**：只读、不做任何写入，报告里照样给出「将会创建/附加/改名」。
func (s *Scanner) SyncFilenames(ctx context.Context, rootID domain.RootID, apply bool) (domain.FilenameSyncReport, error) {
	release, err := s.locks.acquire(ctx, rootID)
	if err != nil {
		return domain.FilenameSyncReport{}, err
	}
	defer release()

	report := domain.FilenameSyncReport{RootID: rootID, Apply: apply, Entries: []domain.FilenameSyncEntry{}}

	var (
		root    *domain.Root
		sources []domain.Source
	)
	if err := s.store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		r, err := tx.Roots().Get(ctx, rootID)
		if err != nil {
			return err
		}
		root = r
		srcs, err := tx.Sources().ListByRoot(ctx, rootID)
		if err != nil {
			return err
		}
		sources = srcs
		return nil
	}); err != nil {
		return report, err
	}

	if !root.FilenameTags {
		report.Diagnostics = append(report.Diagnostics, domain.Diagnostic{
			Code:    string(domain.FilenameSyncDisabled),
			Message: "该根未开启文件名同步（roots.filename_tags=0）；如需启用请由管理员开启",
		})
		return report, nil
	}
	if st, statErr := os.Stat(root.Path); statErr != nil || !st.IsDir() {
		report.Diagnostics = append(report.Diagnostics, domain.Diagnostic{
			Code:    string(domain.FilenameSyncWriteDenied),
			Message: "根目录不可访问",
		})
		return report, nil
	}

	policy := FileNameSyncPolicy()
	for _, src := range sources {
		if src.Status == domain.SourceMissing {
			// 已缺失的来源不参与同步：改名一个不存在的文件没有意义。
			continue
		}
		report.Scanned++
		entry, err := s.syncOne(ctx, root, src, policy, apply, true)
		if err != nil {
			return report, err
		}
		report.Entries = append(report.Entries, entry)
		switch entry.Reason {
		case domain.FilenameSyncTagged:
			report.Tagged++
		case domain.FilenameSyncRenamed:
			report.Renamed++
		case domain.FilenameSyncUnchanged:
			// 既未补标签也未改名：不计入 Skipped，也不计入动作数。
		default:
			report.Skipped++
		}
	}
	return report, nil
}

// syncOne 处理单个来源。
func (s *Scanner) syncOne(ctx context.Context, root *domain.Root, src domain.Source, policy filenametags.Policy, apply bool, fromFilename bool) (domain.FilenameSyncEntry, error) {
	entry := domain.FilenameSyncEntry{SourceID: src.ID, OldRelPath: src.RelPath, Reason: domain.FilenameSyncUnchanged}

	base := path.Base(src.RelPath)
	name, err := filenametags.Parse(policy, base)
	if err != nil {
		entry.Reason = domain.FilenameSyncInvalidName
		entry.Detail = err.Error()
		return entry, nil
	}
	// 版本词元**不是**标签：它是模型的版本号（ADR 0003）。
	//
	// 把它当标签会有两个连锁后果（实测形状）：
	//   1. 自定义分面里出现 "1.0"/"1.9"/"1.10" 这类"标签"，与真正的分类标签混在一起；
	//   2. 名称按标签排序重建时，"1.0" 作为 ASCII 排在 CJK 之前 → `模型_1.0` 变成
	//      `1.0_模型`，而 modelversion.Parse 只认**末尾**版本词元 ⇒ 下次扫描解析不出
	//      版本 ⇒ 组键变化 ⇒ 一个模型的多版本被拆成多个独立模型。
	// 因此：识别出的末尾版本词元既不建标签、也不参与排序，而是固定留在名称末尾。
	parsed := modelversion.Parse(modelversion.DefaultPolicy(), base)
	versionCanon := ""
	if parsed.HasVersion {
		// 归一后比较（大小写/全半角/空白不敏感），与 Build/DesiredTokens 同一套口径。
		versionCanon, _ = filenametags.TokenFromTagName(policy, parsed.VersionLabel)
	}

	// 1) 读模型与现有标签（只读事务）。
	var (
		model *domain.Model
		tags  []domain.Tag
	)
	if err := s.store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		m, err := tx.Models().BySource(ctx, src.ID)
		if err != nil {
			return err
		}
		model = m
		t, err := tx.Models().TagsForModel(ctx, m.ID)
		if err != nil {
			return err
		}
		tags = t
		return nil
	}); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			entry.Reason = domain.FilenameSyncNoModel
			entry.Detail = "来源尚未 ingest，先完成一次扫描/解析"
			return entry, nil
		}
		return entry, err
	}
	entry.ModelID = model.ID

	// 2) 文件名 → 标签（**只**在整根扫描方向执行）。
	//
	// 标签变更触发的同步（SyncModel）绝不能走这一步：否则"移除 cc"会先被
	// 文件名里的 cc 加回来，文件永远改不回 aa_bb（实测自锁）。
	if fromFilename {
		created, attached, attachErr := s.attachFilenameTags(ctx, model.ID, name.Stems, tags, policy, apply, versionCanon)
		if attachErr != nil {
			return entry, attachErr
		}
		entry.CreatedTags = created
		entry.AttachedTags = attached
		if len(created) > 0 || len(attached) > 0 {
			entry.Reason = domain.FilenameSyncTagged
			// 附加后重新读标签，保证下一步的"应有词元"包含刚加的。
			if err := s.store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
				t, err := tx.Models().TagsForModel(ctx, model.ID)
				if err != nil {
					return err
				}
				tags = t
				return nil
			}); err != nil {
				return entry, err
			}
		}
	}
	// 3) 标签 → 文件名：按当前 custom 标签重算应有词元，必要时改名。
	desired := filenametags.DesiredTokens(policy, tags)
	// 历史遗留的"版本标签"（本修复之前由文件名同步建出来的 "1.0"）不再参与重建：
	// 它不是分类标签，留在 desired 里会让新名字多出一个重复的版本词元。
	if versionCanon != "" {
		kept := desired[:0]
		for _, tok := range desired {
			if tok != versionCanon {
				kept = append(kept, tok)
			}
		}
		desired = kept
	}
	if len(desired) == 0 {
		// 没有自定义标签时不把文件名掏空（否则会把 aa_bb.ysm 变成 .ysm）。
		return entry, nil
	}
	target := joinName(desiredWithVersion(desired, parsed), name.Ext)
	if target == base {
		return entry, nil
	}
	entry.NewRelPath = path.Join(path.Dir(src.RelPath), target)
	if path.Dir(src.RelPath) == "." {
		entry.NewRelPath = target
	}

	if !apply {
		entry.Reason = domain.FilenameSyncRenamed
		entry.Detail = "预演：未改文件"
		return entry, nil
	}

	if err := s.renameSource(ctx, root, src, model, entry.OldRelPath, entry.NewRelPath); err != nil {
		var reasonErr *fileNameSyncError
		if errors.As(err, &reasonErr) {
			entry.Reason = reasonErr.reason
			entry.Detail = reasonErr.Error()
			entry.NewRelPath = ""
			return entry, nil
		}
		return entry, err
	}
	entry.Renamed = true
	entry.Reason = domain.FilenameSyncRenamed
	return entry, nil
}

// attachFilenameTags 为文件名词元准备并附加 custom 标签。
//
// 返回新建的标签规范名与本次新附加的标签规范名（都已排序）。
func (s *Scanner) attachFilenameTags(ctx context.Context, modelID domain.ModelID, stems []string, existing []domain.Tag, policy filenametags.Policy, apply bool, skipCanon string) ([]string, []string, error) {
	if len(stems) == 0 {
		return nil, nil, nil
	}
	// have 用**词元**规范形式做键（不是标签 Canonical 的 textnorm 形式）：
	// 两者对含分隔符的名字会分叉——标签 `black_rock` 的词元是 `black-rock`，
	// 若按 textnorm 比较就永远不相等，于是每次同步都给同一个词元**再造一个标签**
	// （`black_rock` 与 `black-rock` 并存，来回改名）。比较口径必须与写入口径同一个函数。
	have := map[string]bool{}
	for _, t := range existing {
		if t.Type != domain.TagCustom {
			continue
		}
		src := t.Name
		if strings.TrimSpace(src) == "" {
			src = t.Canonical
		}
		if tok, err := filenametags.TokenFromTagName(policy, src); err == nil {
			have[tok] = true
		}
	}

	// attached 是"本次要新附加的标签"（预演也要报告），在事务外就能算完。
	var attached []string
	tokenSet := map[string]bool{}
	for _, stem := range stems {
		canonical, convErr := filenametags.TokenFromTagName(policy, stem)
		if convErr != nil {
			// 不合规的词元不参与同步（ADR §3），由调用方报告。
			continue
		}
		if skipCanon != "" && canonical == skipCanon {
			// 末尾版本词元（"1.0"）不是标签，见 syncOne 的注释。
			continue
		}
		key := canonical
		if tokenSet[key] {
			continue
		}
		tokenSet[key] = true
		if have[key] {
			continue
		}
		attached = append(attached, canonical)
	}
	sort.Strings(attached)
	if len(attached) == 0 {
		return nil, nil, nil
	}
	if !apply {
		// 预演：不创建/不附加，直接报告"将会"。
		return nil, attached, nil
	}

	var made []string
	err := s.store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		// 新建了哪些标签只在回调用**局部**变量累加，提交成功后再交给返回值。
		// WithTx 遇 1213/1205 会整段重跑回调（见 mariadb.WithTx）；若直接往命名返回值
		// created 里 append，一次重试就会把同一批标签记两遍，报告里的"新建标签"翻倍。
		made = nil
		ids := make([]domain.TagID, 0, len(attached))
		for _, name := range attached {
			canonical := textnorm.Normalize(name)
			tag, getErr := tx.Tags().ByCanonical(ctx, domain.TagCustom, canonical)
			if getErr != nil {
				if !errors.Is(getErr, domain.ErrNotFound) {
					return getErr
				}
				newTag := domain.Tag{
					ID:        domain.TagID(s.ids.NewID("tag")),
					Type:      domain.TagCustom,
					Name:      name,
					Canonical: canonical,
				}
				if createErr := tx.Tags().Create(ctx, newTag); createErr != nil {
					return createErr
				}
				made = append(made, canonical)
				ids = append(ids, newTag.ID)
				continue
			}
			ids = append(ids, tag.ID)
		}
		m, getErr := tx.Models().Get(ctx, modelID)
		if getErr != nil {
			return getErr
		}
		_, patchErr := tx.Models().PatchMetadata(ctx, modelID, m.RowVersion, domain.MetadataPatch{AddTags: ids}, domain.Time(s.clock.Now()))
		return patchErr
	})
	if err != nil {
		return nil, nil, err
	}
	sort.Strings(made)
	return made, attached, nil
}

// fileNameSyncError 携带"预期内的失败原因"（冲突/不可写等），由 syncOne 转成报告条目。
type fileNameSyncError struct {
	reason domain.FilenameSyncReason
	msg    string
}

func (e *fileNameSyncError) Error() string { return e.msg }

// renameTargetAllowed 决定"目标路径能不能作为这次改名的落点"。
//
// 抽成纯函数是为了让三条判定能逐条测（尤其是"目标存在但就是源自己"这条——
// 它只在大小写不敏感的文件系统上出现，Linux 上无法直接复现）。
func renameTargetAllowed(srcInfo os.FileInfo, dstInfo os.FileInfo, dstErr error) (bool, error) {
	switch {
	case dstErr == nil:
		// 目标存在：是同一份文件（仅大小写改名）才允许，其余一律拒绝，绝不覆盖。
		if srcInfo != nil && os.SameFile(srcInfo, dstInfo) {
			return true, nil
		}
		return false, &fileNameSyncError{
			reason: domain.FilenameSyncTargetExists,
			msg:    "目标文件名已存在，拒绝覆盖",
		}
	case errors.Is(dstErr, os.ErrNotExist):
		return true, nil
	default:
		return false, &fileNameSyncError{
			reason: domain.FilenameSyncWriteDenied,
			msg:    "无法检查目标路径: " + dstErr.Error(),
		}
	}
}

// renameSource 执行「改文件 → 改数据库 → 审计」，失败时把文件改回去。
func (s *Scanner) renameSource(ctx context.Context, root *domain.Root, src domain.Source, model *domain.Model, oldRel, newRel string) error {
	oldAbs := filepath.Join(root.Path, filepath.FromSlash(oldRel))
	newAbs := filepath.Join(root.Path, filepath.FromSlash(newRel))

	// 目标已存在（含大小写不敏感冲突）→ 拒绝，绝不覆盖。
	//
	// "★ 除非目标就是源自己"：大小写不敏感的文件系统（Windows NTFS 默认）上，把
	// `AA_BB` 规范化成 `aa_bb` 时 `Stat("aa_bb")` 命中的正是**源文件本身**——旧实现
	// 因此永远报 TARGET_EXISTS，用户看到"目标文件名已存在"却找不到冲突文件，
	// 这个文件从此再也没法被同步。用 os.SameFile 判断"是不是同一个 inode/文件"，
	// 是同一份就允许这次（仅大小写的）改名。
	srcInfo, err := os.Lstat(oldAbs)
	if err != nil {
		return &fileNameSyncError{reason: domain.FilenameSyncWriteDenied, msg: "无法检查源路径: " + err.Error()}
	}
	dstInfo, dstErr := os.Lstat(newAbs)
	allow, reason := renameTargetAllowed(srcInfo, dstInfo, dstErr)
	if !allow {
		return reason
	}
	// 同目录内改名；不跨目录（跨目录属于移动，不在本功能范围）。
	if path.Dir(oldRel) != path.Dir(newRel) {
		return &fileNameSyncError{reason: domain.FilenameSyncRenameFailed, msg: "目标与源不在同一目录"}
	}

	if err := os.Rename(oldAbs, newAbs); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return &fileNameSyncError{reason: domain.FilenameSyncWriteDenied, msg: "根目录不可写: " + err.Error()}
		}
		return &fileNameSyncError{reason: domain.FilenameSyncRenameFailed, msg: "改文件名失败: " + err.Error()}
	}

	now := domain.Time(s.clock.Now())
	persistErr := s.store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Sources().Rename(ctx, src.ID, newRel, now); err != nil {
			return err
		}
		// 重新读模型：上一步"补标签"已经把 row_version 推进过，
		// 用进入本函数时读到的版本会必然 412（这里踩过）。
		fresh, err := tx.Models().Get(ctx, model.ID)
		if err != nil {
			return err
		}
		if _, err := tx.Models().PatchMetadata(ctx, fresh.ID, fresh.RowVersion, domain.MetadataPatch{
			DisplayName: strPtr(path.Base(newRel)),
		}, now); err != nil {
			return err
		}
		return tx.Audit().Append(ctx, domain.AuditEvent{
			ID:         domain.AuditEventID(s.ids.NewID("aud")),
			Action:     "source.rename",
			ObjectType: "source",
			ObjectID:   string(src.ID),
			Detail:     oldRel + " → " + newRel,
			At:         now,
		})
	})
	if persistErr != nil {
		// 回滚文件：宁可保持"什么都没发生"，也不要留下库/文件不一致。
		if rbErr := os.Rename(newAbs, oldAbs); rbErr != nil {
			return fmt.Errorf("scanner: 数据库更新失败(%v)，且回滚文件名也失败(%v)：请人工检查 %s", persistErr, rbErr, newAbs)
		}
		if errors.Is(persistErr, domain.ErrPreconditionFailed) {
			return &fileNameSyncError{reason: domain.FilenameSyncTargetExists, msg: "数据库里同路径已存在（并发改名？），已回滚文件名"}
		}
		return &fileNameSyncError{reason: domain.FilenameSyncPersistFailed, msg: persistErr.Error()}
	}
	return nil
}

// joinName 把词元与扩展名拼回文件名。
func joinName(tokens []string, ext string) string {
	return strings.Join(tokens, FileNameSyncPolicy().Separator) + ext
}

// desiredWithVersion 在排好序的词元后面补回末尾版本词元。
//
// 为什么单独补：DesiredTokens 只认标签，版本词元不是标签（见 syncOne），但文件名必须
// 保留它——否则 modelversion.Parse 认不出这是同一模型的哪个版本，版本组会在下次扫描时
// 解体（`模型_1.0` → `1.0_模型` → 三个版本变三个模型）。
//
// 位置固定在**末尾**是因为 Parse 只认末尾的版本词元（"模型_1.0_extra" 不算版本）。
func desiredWithVersion(desired []string, parsed modelversion.Parsed) []string {
	if !parsed.HasVersion {
		return desired
	}
	out := make([]string, 0, len(desired)+1)
	out = append(out, desired...)
	return append(out, parsed.VersionLabel)
}

func strPtr(s string) *string { return &s }

// SyncModel 对单个模型做一次「标签 → 文件名」同步（供标签变更后自动改名）。
//
// 只在模型所属根开启 filename_tags 时动作；未开启时返回 Unchanged（不是错误）。
func (s *Scanner) SyncModel(ctx context.Context, modelID domain.ModelID) (domain.FilenameSyncEntry, error) {
	var (
		root *domain.Root
		src  *domain.Source
	)
	if err := s.store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		m, err := tx.Models().Get(ctx, modelID)
		if err != nil {
			return err
		}
		s0, err := tx.Sources().Get(ctx, m.SourceID)
		if err != nil {
			return err
		}
		r, err := tx.Roots().Get(ctx, s0.RootID)
		if err != nil {
			return err
		}
		root, src = r, s0
		return nil
	}); err != nil {
		return domain.FilenameSyncEntry{ModelID: modelID, Reason: domain.FilenameSyncNoModel}, err
	}
	if !root.FilenameTags {
		return domain.FilenameSyncEntry{ModelID: modelID, Reason: domain.FilenameSyncDisabled, OldRelPath: src.RelPath}, nil
	}

	release, err := s.locks.acquire(ctx, root.ID)
	if err != nil {
		return domain.FilenameSyncEntry{}, err
	}
	defer release()
	// 标签变更路径只做"标签 → 文件名"。
	// 若这里也做"文件名 → 标签"，刚摘掉的标签会被（尚未改名的）文件名立刻加回来，
	// 形成自锁：移除 cc → 同步先看到文件名里的 cc 又加回 → 永远改不回 aa_bb。
	return s.syncOne(ctx, root, *src, FileNameSyncPolicy(), true, false)
}
