package catalog

import (
	"context"
	"errors"
	"strings"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// Review 提交审核结论。仅 admin 可调用（管理权不等于受限资产读取权）。
//
// expected 是 If-Match 带来的版代次，按 revision.Generation 做 CAS：
// 不符返回 domain.ErrPreconditionFailed。
//
// 批准：必须给出年龄分级（类型必须为 rating），随后以代次 CAS 发布候选版本
// （RevisionRepo.Publish 代次不符返回 domain.ErrPreconditionFailed），
// 把已发布指针切到该版本并清空候选指针。
//
// 拒绝：撤销发布指针（published=nil）但保留候选指针与全部索引数据，
// 不做删除、不发布版本。
//
// 两条路径都递增 catalog_epoch（仓储提供 SettingsRepo 时），使既有游标失效。
func (s *Service) Review(ctx context.Context, tx app.Tx, p domain.Principal, rev domain.RevisionID, expected int64, dec app.ReviewDecision) error {
	if !p.IsAdmin() {
		// 先判角色：不向非管理员泄漏版本是否存在。
		return domain.ErrForbidden
	}

	r, err := tx.Revisions().Get(ctx, rev)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return domain.ErrNotFound
		}
		return err
	}
	if r == nil {
		return domain.ErrNotFound
	}
	if expected != r.Generation {
		return domain.ErrPreconditionFailed
	}

	now := s.now()

	if !dec.Approve {
		// 拒绝：撤销发布指针，保留候选与索引（仍可再次审核）。
		candidate := r.ID
		if err := tx.Models().SetState(ctx, r.ModelID, domain.ModelRejected, nil, &candidate, now); err != nil {
			return err
		}
		return bumpCatalog(ctx, tx, now)
	}

	if _, err := s.validateRatingTag(ctx, tx, dec.RatingTagID); err != nil {
		return err
	}

	if err := tx.Revisions().Publish(ctx, r.ID, r.Generation, now); err != nil {
		return err
	}
	published := r.ID
	if err := tx.Models().SetState(ctx, r.ModelID, domain.ModelPublished, &published, nil, now); err != nil {
		return err
	}
	return bumpCatalog(ctx, tx, now)
}

// validateRatingTag 校验批准所需的年龄分级标签：必填、存在、类型为 rating。
func (s *Service) validateRatingTag(ctx context.Context, tx app.Tx, id *domain.TagID) (domain.TagID, error) {
	if id == nil || strings.TrimSpace(string(*id)) == "" {
		return "", domain.NewValidation(domain.FieldError{
			Field:  "ratingTagId",
			Reason: "required when approving",
		})
	}
	tag, err := tx.Tags().Get(ctx, *id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return "", domain.NewValidation(domain.FieldError{Field: "ratingTagId", Reason: "unknown tag"})
		}
		return "", err
	}
	if tag == nil {
		return "", domain.NewValidation(domain.FieldError{Field: "ratingTagId", Reason: "unknown tag"})
	}
	if tag.Type != domain.TagRating {
		return "", domain.NewValidation(domain.FieldError{
			Field:  "ratingTagId",
			Reason: "tag type must be rating",
		})
	}
	return tag.ID, nil
}
