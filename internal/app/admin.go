package app

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// ---- 根目录与作业 ----

// CreateRoot 配置可信根目录（管理员）。不提供任意路径浏览器。
// CreateRoot 配置可信根目录（管理员）。trusted=true 表示管理员显式声明该根内容可信。
func (a *App) CreateRoot(ctx context.Context, p domain.Principal, path, label string, trusted bool) (*domain.Root, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	if path == "" {
		return nil, domain.NewValidation(domain.FieldError{Field: "path", Reason: "required"})
	}
	root := domain.Root{
		ID:      domain.RootID(a.ids.NewID(PrefixRoot)),
		Path:    path,
		Label:   label,
		Enabled: true,
		Trusted: trusted,
		// DownloadEnabled 必须与 DDL 默认一致（列默认 1 = 不额外限制）：
		// 适配器的 Create 有意不写该列（否则零值会把所有新根静默关掉下载，
		// 见 mariadb/roots.go 的说明），所以这里的值就是 201 响应体里对外显示的状态，
		// 必须由用例层显式置 true，否则 POST 返回 false 而 GET（读库）返回 true。
		DownloadEnabled: true,
		CreatedAt:       domain.Time(a.clock.Now()),
	}
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		if err := tx.Roots().Create(ctx, root); err != nil {
			return err
		}
		detail := "trusted=false"
		if trusted {
			detail = "trusted=true"
		}
		return a.audit(ctx, tx, p, "root.create", "root", string(root.ID), detail)
	})
	if err != nil {
		return nil, err
	}
	return &root, nil
}

// Roots 列出根目录（管理员）。
func (a *App) Roots(ctx context.Context, p domain.Principal) ([]domain.Root, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	var out []domain.Root
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		var err error
		out, err = tx.Roots().List(ctx)
		return err
	})
	return out, err
}

// RequestScan 入队一次根目录扫描并返回作业 ID。
func (a *App) RequestScan(ctx context.Context, p domain.Principal, rootID domain.RootID) (*ScanAccepted, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	if a.queue == nil {
		return nil, domain.ErrUnsupported
	}
	var jobID domain.JobID
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Roots().Get(ctx, rootID); err != nil {
			return domain.ErrNotFound
		}
		id, _, err := a.queue.EnqueueTx(ctx, tx, domain.Job{
			ID:        domain.JobID(a.ids.NewID(PrefixJob)),
			Kind:      domain.JobScanRoot,
			DedupeKey: "scan:" + string(rootID),
			Payload:   string(rootID),
			State:     domain.JobQueued,
			CreatedAt: domain.Time(a.clock.Now()),
		})
		if err != nil {
			return err
		}
		jobID = id
		return a.audit(ctx, tx, p, "root.scan", "root", string(rootID), string(id))
	})
	if err != nil {
		return nil, err
	}
	return &ScanAccepted{JobID: jobID}, nil
}

// Job 返回作业状态（管理员）。
func (a *App) Job(ctx context.Context, p domain.Principal, id domain.JobID) (*domain.JobView, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	var out *domain.JobView
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		j, err := tx.Jobs().Get(ctx, id)
		if err != nil {
			return domain.ErrNotFound
		}
		out = &domain.JobView{
			ID: j.ID, Kind: j.Kind, State: j.State, Attempts: j.Attempts,
			LastError: j.LastError, CreatedAt: j.CreatedAt, UpdatedAt: j.UpdatedAt, FinishedAt: j.FinishedAt,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// JobEvents 是作业状态的 SSE 数据源：先校验权限，再按 1 秒粒度轮询状态变化。
//
// 说明：首版用轮询而不是全局事件总线，因为总线难以保证「会话或权限变化即关闭」
// （设计稿 §7.2）。调用方 ctx 取消（含中间件检测到撤权）即关闭通道。
func (a *App) JobEvents(ctx context.Context, p domain.Principal, id domain.JobID) (<-chan JobEvent, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	// 首先确认作业存在且当前主体有权查看，避免用事件流探测作业是否存在。
	if _, err := a.Job(ctx, p, id); err != nil {
		return nil, err
	}
	ch := make(chan JobEvent, 4)
	go func() {
		defer close(ch)
		var last domain.JobState
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			view, err := a.Job(ctx, p, id)
			if err != nil {
				return
			}
			if view.State != last {
				last = view.State
				select {
				case ch <- JobEvent{JobID: id, State: view.State, Detail: view.LastError}:
				case <-ctx.Done():
					return
				}
			}
			if view.State == domain.JobSucceeded || view.State == domain.JobFailed || view.State == domain.JobCanceled {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return ch, nil
}

// ---- 账户、组 ----

// Users 列出账户（管理员）。
// Users 返回一页账户与**续页游标**（没有更多时为空串）。
//
// 游标是"最后一个账户的 ID"（仓储按 id 升序续页）。回传它是因为界面此前只能显示
// 前 100 个账户、且没有任何"还有更多"的提示——账户较多的部署里，后创建的管理员
// 在界面上根本不存在。
func (a *App) Users(ctx context.Context, p domain.Principal, after string, limit int) ([]domain.User, string, error) {
	if !p.IsAdmin() {
		return nil, "", domain.ErrForbidden
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	var out []domain.User
	var next string
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		var err error
		out, err = tx.Identities().ListUsers(ctx, domain.UserID(after), limit)
		if err != nil {
			return err
		}
		if len(out) == limit && len(out) > 0 {
			next = string(out[len(out)-1].ID)
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return out, next, nil
}

// CreateUser 创建账户（管理员）。口令哈希在事务外计算，避免占用 SQLite 单写锁。
func (a *App) CreateUser(ctx context.Context, p domain.Principal, req CreateUserRequest) (*domain.User, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	var fields []domain.FieldError
	if len(req.Username) < 3 {
		fields = append(fields, domain.FieldError{Field: "username", Reason: "too short"})
	}
	if len(req.Password) < 12 {
		fields = append(fields, domain.FieldError{Field: "password", Reason: "too short"})
	}
	if !req.Role.Valid() {
		fields = append(fields, domain.FieldError{Field: "role", Reason: "unknown role"})
	}
	if len(fields) > 0 {
		return nil, domain.NewValidation(fields...)
	}
	hash, err := a.hasher.Hash(req.Password)
	if err != nil {
		return nil, err
	}
	now := domain.Time(a.clock.Now())
	u := domain.User{
		ID:           domain.UserID(a.ids.NewID(PrefixUser)),
		Username:     req.Username,
		PasswordHash: hash,
		Role:         req.Role,
		Active:       true,
		RowVersion:   1,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	err = a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		if err := tx.Identities().CreateUser(ctx, u); err != nil {
			return err
		}
		for _, gid := range req.Groups {
			if _, err := tx.Identities().GroupByID(ctx, gid); err != nil {
				return domain.NewValidation(domain.FieldError{Field: "groups", Reason: "unknown group"})
			}
			if err := tx.Identities().AddMember(ctx, gid, u.ID); err != nil {
				return err
			}
		}
		return a.audit(ctx, tx, p, "user.create", "user", string(u.ID), "role="+string(u.Role))
	})
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// UpdateUser 更新账户（管理员）。
func (a *App) UpdateUser(ctx context.Context, p domain.Principal, id domain.UserID, req UpdateUserRequest) (*domain.User, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	var hash string
	if req.Password != nil {
		if len(*req.Password) < 12 {
			return nil, domain.NewValidation(domain.FieldError{Field: "password", Reason: "too short"})
		}
		h, err := a.hasher.Hash(*req.Password)
		if err != nil {
			return nil, err
		}
		hash = h
	}
	var out *domain.User
	now := domain.Time(a.clock.Now())
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		u, err := tx.Identities().UserByID(ctx, id)
		if err != nil {
			return domain.ErrNotFound
		}
		if req.ExpectedRowVersion != 0 && u.RowVersion != req.ExpectedRowVersion {
			return domain.ErrPreconditionFailed
		}
		policyChanged := false
		if req.Role != nil {
			if !req.Role.Valid() {
				return domain.NewValidation(domain.FieldError{Field: "role", Reason: "unknown role"})
			}
			rv, err := tx.Identities().UpdateUserRole(ctx, id, *req.Role, u.RowVersion, now)
			if err != nil {
				return err
			}
			u.Role = *req.Role
			u.RowVersion = rv
			policyChanged = true
		}
		if req.Active != nil {
			rv, err := tx.Identities().UpdateUserActive(ctx, id, *req.Active, u.RowVersion, now)
			if err != nil {
				return err
			}
			u.Active = *req.Active
			u.RowVersion = rv
			if !*req.Active {
				// 禁用账户必须立即失效其会话（设计稿 §10 撤权口径）。
				if _, err := tx.Sessions().DeleteByUser(ctx, id); err != nil {
					return err
				}
			}
		}
		if hash != "" {
			if err := tx.Identities().UpdateUserPassword(ctx, id, hash, now); err != nil {
				return err
			}
		}
		if req.Groups != nil {
			current, err := tx.Identities().GroupsOfUser(ctx, id)
			if err != nil {
				return err
			}
			want := map[domain.GroupID]bool{}
			for _, g := range *req.Groups {
				want[g] = true
			}
			for _, g := range current {
				if !want[g] {
					if err := tx.Identities().RemoveMember(ctx, g, id); err != nil {
						return err
					}
				}
			}
			have := map[domain.GroupID]bool{}
			for _, g := range current {
				have[g] = true
			}
			for g := range want {
				if _, err := tx.Identities().GroupByID(ctx, g); err != nil {
					return domain.NewValidation(domain.FieldError{Field: "groups", Reason: "unknown group"})
				}
				if !have[g] {
					if err := tx.Identities().AddMember(ctx, g, id); err != nil {
						return err
					}
				}
			}
			policyChanged = true
		}
		if policyChanged {
			// 角色或组成员变化即权限变化：提升策略代次让旧游标与旧订阅失效。
			if err := tx.Settings().BumpPolicy(ctx, now); err != nil {
				return err
			}
		}
		if err := a.audit(ctx, tx, p, "user.update", "user", string(id), ""); err != nil {
			return err
		}
		out = u
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Groups 列出组（管理员）。
func (a *App) Groups(ctx context.Context, p domain.Principal) ([]domain.Group, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	var out []domain.Group
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		var err error
		out, err = tx.Identities().ListGroups(ctx, 200)
		return err
	})
	return out, err
}

// CreateGroup 创建组（管理员）。
func (a *App) CreateGroup(ctx context.Context, p domain.Principal, name string) (*domain.Group, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	if name == "" {
		return nil, domain.NewValidation(domain.FieldError{Field: "name", Reason: "required"})
	}
	g := domain.Group{ID: domain.GroupID(a.ids.NewID(PrefixGroup)), Name: name, CreatedAt: domain.Time(a.clock.Now())}
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		if err := tx.Identities().CreateGroup(ctx, g); err != nil {
			return err
		}
		return a.audit(ctx, tx, p, "group.create", "group", string(g.ID), "")
	})
	if err != nil {
		return nil, err
	}
	return &g, nil
}

// GroupMembers 返回一个 ACL 用户组的成员 ID（管理员）。
//
// 为什么必须有读接口：`PUT /admin/groups/{id}/members` 是**整体替换**，而没有读接口时
// 界面上只剩一个"逗号分隔的用户 ID"输入框——用户既看不到现在有谁，也看不出自己正在
// 清空谁；一次手滑就是把这个组的受限读取权限一次性撤光（组是受限标签的唯一授权依据）。
// 有了它，界面才能回显成员、并在提交前说清"将移除 N 人"。
func (a *App) GroupMembers(ctx context.Context, p domain.Principal, id domain.GroupID) ([]domain.UserID, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	var out []domain.UserID
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Identities().GroupByID(ctx, id); err != nil {
			return domain.ErrNotFound
		}
		members, err := tx.Identities().MembersOfGroup(ctx, id)
		if err != nil {
			return err
		}
		out = members
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []domain.UserID{}
	}
	return out, nil
}

// SetGroupMembers 整体替换组成员（管理员）；权限变化提升策略代次。
func (a *App) SetGroupMembers(ctx context.Context, p domain.Principal, id domain.GroupID, userIDs []domain.UserID) error {
	if !p.IsAdmin() {
		return domain.ErrForbidden
	}
	now := domain.Time(a.clock.Now())
	return a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Identities().GroupByID(ctx, id); err != nil {
			return domain.ErrNotFound
		}
		current, err := tx.Identities().MembersOfGroup(ctx, id)
		if err != nil {
			return err
		}
		want := map[domain.UserID]bool{}
		for _, u := range userIDs {
			want[u] = true
		}
		for _, u := range current {
			if !want[u] {
				if err := tx.Identities().RemoveMember(ctx, id, u); err != nil {
					return err
				}
			}
		}
		have := map[domain.UserID]bool{}
		for _, u := range current {
			have[u] = true
		}
		for u := range want {
			if _, err := tx.Identities().UserByID(ctx, u); err != nil {
				if errors.Is(err, domain.ErrNotFound) {
					return domain.NewValidation(domain.FieldError{Field: "userIds", Reason: "unknown user"})
				}
				return err
			}
			if !have[u] {
				if err := tx.Identities().AddMember(ctx, id, u); err != nil {
					return err
				}
			}
		}
		if err := tx.Settings().BumpPolicy(ctx, now); err != nil {
			return err
		}
		return a.audit(ctx, tx, p, "group.members", "group", string(id), strconv.Itoa(len(userIDs)))
	})
}

// SetRootTrusted 变更根目录的可信标记（管理员）。
//
// 置 true 意味着允许在沙箱不可用时解码该根内容，属安全相关的显式授权，必须写审计；
// 置 false 让后续 ingest 立即回到 index-only（已发布预览不受影响）。
func (a *App) SetRootTrusted(ctx context.Context, p domain.Principal, rootID domain.RootID, trusted bool) error {
	if !p.IsAdmin() {
		return domain.ErrForbidden
	}
	return a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		root, err := tx.Roots().Get(ctx, rootID)
		if err != nil {
			return domain.ErrNotFound
		}
		if root.Trusted == trusted {
			return nil
		}
		if err := tx.Roots().SetTrusted(ctx, rootID, trusted); err != nil {
			return err
		}
		detail := "trusted=false"
		if trusted {
			detail = "trusted=true"
		}
		return a.audit(ctx, tx, p, "root.trust", "root", string(rootID), detail)
	})
}

// SetRootDownloadEnabled 收紧/放开该根的原包下载（管理员）。
//
// 这是全局开关（Config.AllowPackageDownload，默认关）之外的第二道收紧：
// 两处都允许才放行，任一处关闭即可收紧（设计稿 §6）。默认值 true 表示"不额外限制"，
// 所以这里真正会被执行的是"关闭"这一侧，属安全相关的显式动作，必须写审计
// （与 SetRootTrusted / SetRootFilenameTags 同口径：值未变时不写、返回 nil）。
func (a *App) SetRootDownloadEnabled(ctx context.Context, p domain.Principal, rootID domain.RootID, enabled bool) error {
	if !p.IsAdmin() {
		return domain.ErrForbidden
	}
	return a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		root, err := tx.Roots().Get(ctx, rootID)
		if err != nil {
			return domain.ErrNotFound
		}
		if root.DownloadEnabled == enabled {
			return nil
		}
		if err := tx.Roots().SetDownloadEnabled(ctx, rootID, enabled); err != nil {
			return err
		}
		detail := "download_enabled=false"
		if enabled {
			detail = "download_enabled=true"
		}
		return a.audit(ctx, tx, p, "root.download_enabled", "root", string(rootID), detail)
	})
}
