package mariadb

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// tagRepo 是标签定义、别名与模型关联。
type tagRepo struct{ q querier }

const tagColumns = `id, type, name, canonical`

func scanTag(s scanner) (*domain.Tag, error) {
	var t domain.Tag
	if err := s.Scan(&t.ID, &t.Type, &t.Name, &t.Canonical); err != nil {
		return nil, err
	}
	return &t, nil
}

// Get 按 ID 取标签。
func (r *tagRepo) Get(ctx context.Context, id domain.TagID) (*domain.Tag, error) {
	t, err := scanTag(r.q.QueryRowContext(ctx, `SELECT `+tagColumns+` FROM tags WHERE id = ?`, id))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("mariadb: tag by id: %w", err)
	}
	return t, nil
}

// ByCanonical 按 (类型, 规范名) 取标签。
func (r *tagRepo) ByCanonical(ctx context.Context, typ domain.TagType, canonical string) (*domain.Tag, error) {
	t, err := scanTag(r.q.QueryRowContext(ctx,
		`SELECT `+tagColumns+` FROM tags WHERE type = ? AND canonical = ?`, string(typ), canonical))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("mariadb: tag by canonical: %w", err)
	}
	return t, nil
}

// Create 新建标签；同类型规范名唯一。
func (r *tagRepo) Create(ctx context.Context, t domain.Tag) error {
	if !t.Type.Valid() {
		return domain.NewValidation(domain.FieldError{Field: "type", Reason: "unknown tag type"})
	}
	_, err := r.q.ExecContext(ctx,
		`INSERT INTO tags (id, type, name, canonical, created_at) VALUES (?, ?, ?, ?, ?)`,
		t.ID, string(t.Type), t.Name, t.Canonical, micro(time.Now().UTC()))
	if err != nil {
		return fmt.Errorf("mariadb: create tag %q: %w", t.Canonical, err)
	}
	return nil
}

// List 按 ID 升序返回一页标签；typ 非 nil 时限定类型。afterID 为空表示从头开始。
func (r *tagRepo) List(ctx context.Context, typ *domain.TagType, afterID domain.TagID, limit int) ([]domain.Tag, error) {
	query := `SELECT ` + tagColumns + ` FROM tags WHERE id > ?`
	args := []any{string(afterID)}
	if typ != nil {
		query += ` AND type = ?`
		args = append(args, string(*typ))
	}
	query += ` ORDER BY id ASC LIMIT ?`
	args = append(args, normalizeLimit(limit))

	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("mariadb: list tags: %w", err)
	}
	return collectTags(rows)
}

// ListAll 返回全部标签（策略与管理页使用；数据量小，不做分页）。
func (r *tagRepo) ListAll(ctx context.Context) ([]domain.Tag, error) {
	rows, err := r.q.QueryContext(ctx,
		`SELECT `+tagColumns+` FROM tags ORDER BY type ASC, canonical ASC`)
	if err != nil {
		return nil, fmt.Errorf("mariadb: list all tags: %w", err)
	}
	return collectTags(rows)
}

func collectTags(rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close() error
}) ([]domain.Tag, error) {
	defer rows.Close()
	out := []domain.Tag{}
	for rows.Next() {
		t, err := scanTag(rows)
		if err != nil {
			return nil, fmt.Errorf("mariadb: scan tag: %w", err)
		}
		out = append(out, *t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate tags: %w", err)
	}
	return out, nil
}

// Rename 修改显示名与规范名（规范名参与唯一约束）。
//
// 标签当前不进词元表（见 terms.go 顶部）；仍重算引用该标签的模型，保证「词元表内容
// 永远等于按当前行重算的结果」，也让将来把标签纳入索引时不会漏掉这条路径。
func (r *tagRepo) Rename(ctx context.Context, id domain.TagID, name, canonical string) error {
	res, err := r.q.ExecContext(ctx, `UPDATE tags SET name = ?, canonical = ? WHERE id = ?`, name, canonical, id)
	if err != nil {
		return fmt.Errorf("mariadb: rename tag: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return reindexTagModels(ctx, r.q, id)
}

// AliasOf 查同类型别名。
func (r *tagRepo) AliasOf(ctx context.Context, typ domain.TagType, alias string) (*domain.TagAlias, error) {
	var a domain.TagAlias
	err := r.q.QueryRowContext(ctx,
		`SELECT alias, type, tag_id, canonical FROM tag_aliases WHERE type = ? AND alias = ?`,
		string(typ), alias).Scan(&a.Alias, &a.Type, &a.TagID, &a.Canonical)
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("mariadb: tag alias: %w", err)
	}
	return &a, nil
}

// AddAlias 登记别名。同一类型下别名不得指向不同标签。
//
// 方言差异：ClientFoundRows 下无法用 ON DUPLICATE KEY UPDATE 的 affected rows 判断
// 「冲突但未更新」，因此用普通 INSERT + 捕获 1062，命中后回查既有映射：
// 指向同一标签则只更新规范名（sqlite 版的 DO UPDATE 分支），指向别的标签则拒绝。
func (r *tagRepo) AddAlias(ctx context.Context, a domain.TagAlias) error {
	_, err := r.q.ExecContext(ctx,
		`INSERT INTO tag_aliases (alias, type, tag_id, canonical) VALUES (?, ?, ?, ?)`,
		a.Alias, string(a.Type), a.TagID, a.Canonical)
	if err == nil {
		return nil
	}
	if !isDuplicateKey(err) {
		return fmt.Errorf("mariadb: add tag alias: %w", err)
	}
	var existing domain.TagID
	if qerr := r.q.QueryRowContext(ctx,
		`SELECT tag_id FROM tag_aliases WHERE type = ? AND alias = ? FOR UPDATE`,
		string(a.Type), a.Alias).Scan(&existing); qerr != nil {
		if qerr == sql.ErrNoRows {
			return fmt.Errorf("mariadb: add tag alias: %w", err)
		}
		return fmt.Errorf("mariadb: add tag alias: %w", qerr)
	}
	if existing != a.TagID {
		// 别名已指向别的标签：按 §4.1「同类型别名不可指向不同标签」拒绝。
		return domain.NewValidation(domain.FieldError{
			Field:  "alias",
			Reason: "alias already maps to a different tag",
		})
	}
	if _, uerr := r.q.ExecContext(ctx,
		`UPDATE tag_aliases SET canonical = ? WHERE type = ? AND alias = ?`,
		a.Canonical, string(a.Type), a.Alias); uerr != nil {
		return fmt.Errorf("mariadb: add tag alias: %w", uerr)
	}
	return nil
}

// Merge 把 from 合并进 into：关联迁移、别名重指、策略按更严格一侧保留，最后删除 from。
func (r *tagRepo) Merge(ctx context.Context, from, into domain.TagID) error {
	if from == into {
		return domain.NewValidation(domain.FieldError{Field: "tagId", Reason: "cannot merge a tag into itself"})
	}
	src, err := r.Get(ctx, from)
	if err != nil {
		return err
	}
	dst, err := r.Get(ctx, into)
	if err != nil {
		return err
	}
	if src.Type != dst.Type {
		return domain.NewValidation(domain.FieldError{Field: "tagId", Reason: "tags must share the same type"})
	}

	if _, err := r.q.ExecContext(ctx,
		`INSERT INTO model_tags (model_id, tag_id) SELECT model_id, ? FROM model_tags WHERE tag_id = ?
		 ON DUPLICATE KEY UPDATE tag_id = VALUES(tag_id)`, into, from); err != nil {
		return fmt.Errorf("mariadb: merge model tags: %w", err)
	}
	if _, err := r.q.ExecContext(ctx, `DELETE FROM model_tags WHERE tag_id = ?`, from); err != nil {
		return fmt.Errorf("mariadb: merge drop model tags: %w", err)
	}
	// 组标签索引跟着合并（model_group_tags 是 model_tags 的派生数据）。
	// 与上面两条语句一一对应、在同一个事务里：合并只影响"曾经持有 from 的那些组"，
	// 它们的标签集在合并后确定地多了 into——所以把 from 的组键整份搬到 into 再删掉 from 即可，
	// 不需要按组重算（重算要逐组跑两条语句，而组数可能上千）。
	// ON DUPLICATE KEY UPDATE 与 model_tags 的那条同形：已存在的 (组键, into) 保持原样。
	if _, err := r.q.ExecContext(ctx,
		`INSERT INTO model_group_tags (group_key, tag_id)
		 SELECT DISTINCT src.group_key, ? FROM model_group_tags src WHERE src.tag_id = ?
		 ON DUPLICATE KEY UPDATE tag_id = model_group_tags.tag_id`, into, from); err != nil {
		return fmt.Errorf("mariadb: merge group tags: %w", err)
	}
	if _, err := r.q.ExecContext(ctx, `DELETE FROM model_group_tags WHERE tag_id = ?`, from); err != nil {
		return fmt.Errorf("mariadb: merge drop group tags: %w", err)
	}
	if _, err := r.q.ExecContext(ctx,
		`UPDATE tag_aliases SET tag_id = ?, canonical = ? WHERE tag_id = ?`,
		into, dst.Canonical, from); err != nil {
		return fmt.Errorf("mariadb: merge aliases: %w", err)
	}
	// 被合并标签的规范名保留为别名，避免旧检索条件失效。
	if _, err := r.q.ExecContext(ctx,
		`INSERT INTO tag_aliases (alias, type, tag_id, canonical) VALUES (?, ?, ?, ?)
		 ON DUPLICATE KEY UPDATE alias = alias`, src.Canonical, string(src.Type), into, dst.Canonical); err != nil {
		return fmt.Errorf("mariadb: merge keep alias: %w", err)
	}

	if err := r.mergePolicy(ctx, from, into); err != nil {
		return err
	}

	res, err := r.q.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, from)
	if err != nil {
		return fmt.Errorf("mariadb: merge delete source tag: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return reindexTagModels(ctx, r.q, into)
}

// mergePolicy 处理受限标签合并：只保留更严格的一侧，绝不因合并放宽读取范围。
//
//   - from 无策略：保持 into 现状。
//   - from 有策略且 into 无策略：把 from 的允许组集合复制给 into。
//   - 两侧都有策略：取交集（更严格）。
func (r *tagRepo) mergePolicy(ctx context.Context, from, into domain.TagID) error {
	var fromHas, intoHas int
	if err := r.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM tag_policies WHERE tag_id = ?`, from).Scan(&fromHas); err != nil {
		return fmt.Errorf("mariadb: merge policy probe: %w", err)
	}
	if fromHas == 0 {
		return nil
	}
	if err := r.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM tag_policies WHERE tag_id = ?`, into).Scan(&intoHas); err != nil {
		return fmt.Errorf("mariadb: merge policy probe: %w", err)
	}
	if intoHas == 0 {
		if _, err := r.q.ExecContext(ctx,
			`INSERT INTO tag_policies (tag_id, updated_at) VALUES (?, ?)
			 ON DUPLICATE KEY UPDATE updated_at = updated_at`,
			into, micro(time.Now().UTC())); err != nil {
			return fmt.Errorf("mariadb: merge policy create: %w", err)
		}
		if _, err := r.q.ExecContext(ctx,
			`INSERT INTO tag_policy_groups (tag_id, group_id) SELECT ?, group_id FROM tag_policy_groups WHERE tag_id = ?
			 ON DUPLICATE KEY UPDATE group_id = VALUES(group_id)`, into, from); err != nil {
			return fmt.Errorf("mariadb: merge policy copy: %w", err)
		}
		return nil
	}
	// 两侧都有策略：交集，但交集为空时保留空集合（= 谁都不可读，仍是 fail-closed）。
	if _, err := r.q.ExecContext(ctx,
		`DELETE FROM tag_policy_groups
		 WHERE tag_id = ?
		   AND group_id NOT IN (SELECT group_id FROM tag_policy_groups WHERE tag_id = ?)`, into, from); err != nil {
		return fmt.Errorf("mariadb: merge policy intersect: %w", err)
	}
	return nil
}

// Delete 删除标签定义。仍被模型引用的受限标签必须由管理员先解除策略，禁止直接删除。
func (r *tagRepo) Delete(ctx context.Context, id domain.TagID) error {
	var policyRows, references int
	if err := r.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM tag_policies WHERE tag_id = ?`, id).Scan(&policyRows); err != nil {
		return fmt.Errorf("mariadb: delete tag probe: %w", err)
	}
	if err := r.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM model_tags WHERE tag_id = ?`, id).Scan(&references); err != nil {
		return fmt.Errorf("mariadb: delete tag probe: %w", err)
	}
	if policyRows > 0 && references > 0 {
		// 设计稿 §4.2：禁止删除仍被模型引用的受限标签（冲突语义，交由上层提示先改策略）。
		return domain.ErrPreconditionFailed
	}
	// 组标签索引里该标签的行也是派生数据：标签删除后 model_tags 由外键级联清空，
	// 这里必须同步清掉索引，否则 model_group_tags 会留下指向不存在标签的孤儿行
	// （读路径 JOIN tags 会把它过滤掉，但集合不变量已经破了——下一次很难查）。
	if _, err := r.q.ExecContext(ctx, `DELETE FROM model_group_tags WHERE tag_id = ?`, id); err != nil {
		return fmt.Errorf("mariadb: delete tag group rows: %w", err)
	}
	res, err := r.q.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("mariadb: delete tag: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// CountReferences 返回引用该标签的模型数（不受可见性限制，仅供管理员校验删除）。
func (r *tagRepo) CountReferences(ctx context.Context, id domain.TagID) (int, error) {
	var n int
	if err := r.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM model_tags WHERE tag_id = ?`, id).Scan(&n); err != nil {
		return 0, fmt.Errorf("mariadb: count tag references: %w", err)
	}
	return n, nil
}
