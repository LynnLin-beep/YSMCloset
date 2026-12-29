package catalog_test

import (
	"context"
	"errors"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

func TestReviewRequiresAdmin(t *testing.T) {
	for _, p := range []domain.Principal{
		{UserID: "u-editor", Role: domain.RoleEditor, Active: true},
		{UserID: "u-viewer", Role: domain.RoleViewer, Active: true},
	} {
		f := newFixture(t, true)
		err := f.svc.Review(context.Background(), f.tx, p, revisionID, 4, app.ReviewDecision{
			Approve:     true,
			RatingTagID: tagPtr(tagRating),
		})
		if !errors.Is(err, domain.ErrForbidden) {
			t.Fatalf("角色 %s: err = %v, want domain.ErrForbidden", p.Role, err)
		}
		assertNoWrites(t, f)
	}
}

// TestReviewApproveRequiresRatingTag 批准必须给年龄分级：缺失即 422，不发布。
func TestReviewApproveRequiresRatingTag(t *testing.T) {
	f := newFixture(t, true)
	err := f.svc.Review(context.Background(), f.tx, f.admin, revisionID, 4, app.ReviewDecision{Approve: true})
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("err = %v, want domain.ErrValidation", err)
	}
	var ve *domain.ValidationError
	if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != "ratingTagId" {
		t.Fatalf("校验错误应指向 ratingTagId, got %#v", err)
	}
	assertNoWrites(t, f)
}

// TestReviewApproveRejectsNonRatingTag 分级标签类型必须是 rating，防止把作品标签当分级。
func TestReviewApproveRejectsNonRatingTag(t *testing.T) {
	cases := map[string]*domain.TagID{
		"author_tag":  tagPtr(tagAuthor),
		"unknown_tag": tagPtr("tag-missing"),
	}
	for name, id := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, true)
			err := f.svc.Review(context.Background(), f.tx, f.admin, revisionID, 4, app.ReviewDecision{
				Approve:     true,
				RatingTagID: id,
			})
			if !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("err = %v, want domain.ErrValidation", err)
			}
			assertNoWrites(t, f)
		})
	}
}

// TestReviewApprovePublishesCandidate 批准路径：代次 CAS 发布 + 状态指针切换 + 目录代次递增。
func TestReviewApprovePublishesCandidate(t *testing.T) {
	f := newFixture(t, true)
	err := f.svc.Review(context.Background(), f.tx, f.admin, revisionID, 4, app.ReviewDecision{
		Approve:     true,
		RatingTagID: tagPtr(tagRating),
	})
	if err != nil {
		t.Fatalf("Review 返回错误: %v", err)
	}
	if len(f.tx.revisions.publishCalls) != 1 {
		t.Fatalf("Publish 调用 %d 次, want 1", len(f.tx.revisions.publishCalls))
	}
	if got := f.tx.revisions.publishCalls[0].ExpectedGen; got != 4 {
		t.Fatalf("Publish 期望代次 = %d, want 4", got)
	}
	if len(f.tx.models.setStates) != 1 {
		t.Fatalf("SetState 调用 %d 次, want 1", len(f.tx.models.setStates))
	}
	st := f.tx.models.setStates[0]
	if st.State != domain.ModelPublished {
		t.Fatalf("State = %q, want %q", st.State, domain.ModelPublished)
	}
	if st.Published == nil || *st.Published != revisionID {
		t.Fatalf("Published 指针 = %v, want %q", st.Published, revisionID)
	}
	if st.Candidate != nil {
		t.Fatalf("批准后候选指针应清空, got %q", *st.Candidate)
	}
	if f.settings.catalogBumps != 1 {
		t.Fatalf("catalog_epoch 递增 %d 次, want 1", f.settings.catalogBumps)
	}
}

// TestReviewRejectKeepsIndexAndRevokesPublish 拒绝路径：撤销发布指针，但保留索引（不删除任何数据）。
func TestReviewRejectKeepsIndexAndRevokesPublish(t *testing.T) {
	f := newFixture(t, true)
	err := f.svc.Review(context.Background(), f.tx, f.admin, revisionID, 4, app.ReviewDecision{
		Approve: false,
		Reason:  "分级不当",
	})
	if err != nil {
		t.Fatalf("Review 返回错误: %v", err)
	}
	if len(f.tx.revisions.publishCalls) != 0 {
		t.Fatalf("拒绝不应发布版本: %+v", f.tx.revisions.publishCalls)
	}
	if len(f.tx.models.setStates) != 1 {
		t.Fatalf("SetState 调用 %d 次, want 1", len(f.tx.models.setStates))
	}
	st := f.tx.models.setStates[0]
	if st.State != domain.ModelRejected {
		t.Fatalf("State = %q, want %q", st.State, domain.ModelRejected)
	}
	if st.Published != nil {
		t.Fatalf("拒绝后应撤销发布指针, got %q", *st.Published)
	}
	if st.Candidate == nil || *st.Candidate != revisionID {
		t.Fatalf("拒绝后应保留候选指针（保留索引）, got %v", st.Candidate)
	}
	// 索引保留：模型与标签关联未被删除。
	if m, ok := f.tx.models.models[modelID]; !ok || m.DisplayName != "Miku 小狐" {
		t.Fatalf("拒绝不应删除模型索引: %+v", f.tx.models.models[modelID])
	}
	if f.settings.catalogBumps != 1 {
		t.Fatalf("catalog_epoch 递增 %d 次, want 1", f.settings.catalogBumps)
	}
}

func TestReviewRejectsStaleIfMatch(t *testing.T) {
	f := newFixture(t, true)
	err := f.svc.Review(context.Background(), f.tx, f.admin, revisionID, 3, app.ReviewDecision{
		Approve:     true,
		RatingTagID: tagPtr(tagRating),
	})
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("err = %v, want domain.ErrPreconditionFailed", err)
	}
	assertNoWrites(t, f)
}

func TestReviewUnknownRevision(t *testing.T) {
	f := newFixture(t, true)
	err := f.svc.Review(context.Background(), f.tx, f.admin, "rev-missing", 1, app.ReviewDecision{
		Approve:     true,
		RatingTagID: tagPtr(tagRating),
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want domain.ErrNotFound", err)
	}
	assertNoWrites(t, f)
}

// TestReviewPropagatesPublishCASError 发布代次冲突必须上抛，且不切换状态指针。
func TestReviewPropagatesPublishCASError(t *testing.T) {
	f := newFixture(t, true)
	f.tx.revisions.publishErr = domain.ErrPreconditionFailed
	err := f.svc.Review(context.Background(), f.tx, f.admin, revisionID, 4, app.ReviewDecision{
		Approve:     true,
		RatingTagID: tagPtr(tagRating),
	})
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("err = %v, want domain.ErrPreconditionFailed", err)
	}
	if len(f.tx.models.setStates) != 0 {
		t.Fatalf("发布失败后不应切换状态: %+v", f.tx.models.setStates)
	}
	if f.settings.catalogBumps != 0 {
		t.Fatal("发布失败后不应递增目录代次")
	}
}
